// Package media wraps ffprobe and ffmpeg: what a video holds, pulling audio
// and subtitles out of it, and putting the lektor track back in.
package media

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mac-lucky/ai-lektor/internal/lang"
	"github.com/mac-lucky/ai-lektor/internal/vad"
)

// Rate is the sample rate the mixer works at.
const Rate = 48000

// SpeechRate is the sample rate SpeechPCM decodes to, the one speech detection reads.
const SpeechRate = vad.Rate

// TempoEpsilon: a tempo within this of 1 is played as is. The change would
// be inaudible, and atempo costs a second decode of the clip.
const TempoEpsilon = 0.005

// PadStart is the audio filter for decoding a track to raw PCM. Raw output
// has no timestamps, so a track that starts 1 s into the video would decode
// 1 s short and everything placed on it would play 1 s early; this pads the
// gap with silence.
const PadStart = "aresample=async=1:first_pts=0"

var textSubCodecs = map[string]bool{"subrip": true, "mov_text": true, "ass": true, "ssa": true, "webvtt": true, "text": true}

// Stream is the part of an ffprobe stream entry this tool needs.
type Stream struct {
	Index       int               `json:"index"`
	CodecType   string            `json:"codec_type"`
	CodecName   string            `json:"codec_name"`
	Tags        map[string]string `json:"tags"`
	Disposition map[string]int    `json:"disposition"`
}

func (s Stream) lang() string {
	if l, ok := s.Tags["language"]; ok {
		return strings.ToLower(l)
	}
	return "und"
}

func (s Stream) title() string { return strings.ToLower(s.Tags["title"]) }

// Info is ffprobe's -show_format -show_streams output.
type Info struct {
	Streams []Stream `json:"streams"`
	Format  struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

func Probe(ctx context.Context, path string) (*Info, error) {
	out, err := run(ctx, 2*time.Minute, "ffprobe", "-v", "error", "-print_format", "json", "-show_format", "-show_streams", path)
	if err != nil {
		return nil, err
	}
	info := &Info{}
	if len(bytes.TrimSpace(out)) == 0 {
		return info, nil
	}
	if err := json.Unmarshal(out, info); err != nil {
		return nil, fmt.Errorf("ffprobe %s: %w", path, err)
	}
	return info, nil
}

// Duration in seconds, 0 when unknown.
func (i *Info) Duration() float64 {
	d, err := strconv.ParseFloat(i.Format.Duration, 64)
	if err != nil || math.IsNaN(d) || d < 0 {
		return 0
	}
	return d
}

func (i *Info) streams(kind string) []Stream {
	var out []Stream
	for _, s := range i.Streams {
		if s.CodecType == kind {
			out = append(out, s)
		}
	}
	return out
}

// HasAudioIn reports an audio track in l, by language tag or by a title such
// as "Lektor PL", "Polski" or "Dubbing PL".
func (i *Info) HasAudioIn(l lang.Language) bool {
	for _, s := range i.streams("audio") {
		if slices.Contains(l.Codes, s.lang()) || s.titleNames(l) {
			return true
		}
	}
	return false
}

// titleNames reports a title that names a track in l. "Dubbing" alone names
// no language ("English Dubbing"), so it counts only on an untagged track or
// next to a code of l; matching it on any track would skip such a video forever.
func (s Stream) titleNames(l lang.Language) bool {
	title := s.title()
	for _, w := range l.Titles {
		if strings.Contains(title, w) {
			return true
		}
	}
	if !strings.Contains(title, "dubbing") {
		return false
	}
	// Whole words, or "pl" would match "Diplomat".
	words := strings.FieldsFunc(title, func(r rune) bool { return !unicode.IsLetter(r) })
	return s.lang() == "und" || slices.ContainsFunc(words, func(w string) bool { return slices.Contains(l.Codes, w) })
}

// OriginalAudio is the index among audio streams of the track to put the
// lektor over: the first one not in l and not a lektor, preferring the
// default. -1 if none.
//
// The default track is what a player picks, and so what the release considers
// the original.
func (i *Info) OriginalAudio(l lang.Language) int {
	var candidates []int
	audio := i.streams("audio")
	for n, s := range audio {
		if !slices.Contains(l.Codes, s.lang()) && !strings.Contains(s.title(), "lektor") {
			candidates = append(candidates, n)
		}
	}
	if len(candidates) == 0 {
		return -1
	}
	for _, n := range candidates {
		if audio[n].Disposition["default"] != 0 {
			return n
		}
	}
	return candidates[0]
}

// EmbeddedSubtitle is the index among subtitle streams of a text subtitle in
// l (not forced, not hearing-impaired), or -1.
func (i *Info) EmbeddedSubtitle(l lang.Language) int {
	for n, s := range i.streams("subtitle") {
		if slices.Contains(l.Codes, s.lang()) && textSubCodecs[s.CodecName] &&
			s.Disposition["forced"] == 0 && s.Disposition["hearing_impaired"] == 0 {
			return n
		}
	}
	return -1
}

// SidecarSubtitle is the .srt in l next to the video, or "".
func SidecarSubtitle(video string, l lang.Language) string { return Sidecar(video, l.Codes...) }

// SidecarSubtitleIn is SidecarSubtitle on entries, a listing of the video's
// directory already read.
func SidecarSubtitleIn(video string, entries []os.DirEntry, l lang.Language) string {
	return sidecarIn(video, entries, l.Codes)
}

// Sidecar is the .srt next to the video whose first tag is one of langs
// (<stem>.pl.srt, <stem>.PL.hi.srt, ...), matched case-insensitively,
// skipping forced files and preferring non-HI ones. "" if none.
func Sidecar(video string, langs ...string) string {
	entries, err := os.ReadDir(filepath.Dir(video))
	if err != nil {
		return ""
	}
	return sidecarIn(video, entries, langs)
}

func sidecarIn(video string, entries []os.DirEntry, langs []string) string {
	dir := filepath.Dir(video)
	base := filepath.Base(video)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	type candidate struct {
		hi   bool
		tags int
		path string
	}
	var found []candidate
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, stem+".") || strings.ToLower(filepath.Ext(name)) != ".srt" {
			continue
		}
		mid := ""
		if len(name)-len(".srt") > len(stem)+1 {
			mid = name[len(stem)+1 : len(name)-len(".srt")]
		}
		tags := strings.Split(strings.ToLower(mid), ".")
		matches := func(l string) bool { return strings.EqualFold(l, tags[0]) }
		if !slices.ContainsFunc(langs, matches) || slices.Contains(tags, "forced") {
			continue
		}
		found = append(found, candidate{slices.Contains(tags, "hi") || slices.Contains(tags, "sdh"), len(tags), filepath.Join(dir, name)})
	}
	if len(found) == 0 {
		return ""
	}
	// Plain before HI, then the fewest extra tags, then by name.
	return slices.MinFunc(found, func(x, y candidate) int {
		if x.hi != y.hi {
			if x.hi {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(x.tags, y.tags), strings.Compare(x.path, y.path))
	}).path
}

// ExtractSubtitle writes subtitle stream `index` of the video to dst as SRT.
// The demuxer reads the whole file to find the subtitle packets, as long as
// the audio decode: an 86 GB 4K remux takes 15 minutes on an idle array.
func ExtractSubtitle(ctx context.Context, video string, index int, dst string) error {
	_, err := run(ctx, time.Hour, "ffmpeg", "-v", "error", "-y", "-i", video,
		"-map", fmt.Sprintf("0:s:%d", index), "-f", "srt", dst)
	return err
}

// TrackChannels is how many channels SpeechPCM's track copy has.
const TrackChannels = 2

// Subtitle asks SpeechPCM to write subtitle stream Index (among subtitle
// streams) to Out as SRT in the same read; Out "" asks for none.
type Subtitle struct {
	Index int
	Out   string
}

// SpeechPCM decodes audio stream `audioIndex` to 16 kHz mono signed 16-bit
// samples, optionally only [start, start+length) seconds (length <= 0: to the end).
// With length <= 0, expect is how many seconds the decode should yield (0 if
// unknown); it only sizes the buffer, so a whole film is not grown by append,
// which copies it over and over and peaks at twice its size.
//
// With track set, the same decode also writes the stream there as raw
// TrackChannels float32 at Rate, the input the mixer reads. Reading the audio
// out of a 4K remux on the array runs at about 20x realtime, minutes for a
// film, so the video is read once rather than again for the mix. A stream
// copy would be smaller but loses the track's start delay (PadStart).
//
// With sub.Out set, the same read also extracts that subtitle, which would
// otherwise take a read of the whole file of its own (ExtractSubtitle). Its
// times would follow a window's cut, so it needs the whole file.
func SpeechPCM(ctx context.Context, video string, audioIndex int, start, length, expect float64, track string, sub Subtitle) ([]int16, error) {
	if sub.Out != "" && (start > 0 || length > 0) {
		return nil, errors.New("a subtitle comes out of the whole file only, not a window")
	}
	args := []string{"-v", "error", "-y"}
	if start > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", start))
	}
	if length > 0 {
		args = append(args, "-t", fmt.Sprintf("%.3f", length))
		expect = length
	}
	stream := fmt.Sprintf("0:a:%d", audioIndex)
	args = append(args, "-i", video, "-map", stream, "-af", PadStart,
		"-ac", "1", "-ar", strconv.Itoa(SpeechRate), "-f", "s16le", "-")
	if track != "" {
		args = append(args, "-map", stream, "-af", PadStart,
			"-ac", strconv.Itoa(TrackChannels), "-ar", strconv.Itoa(Rate), "-f", "f32le", track)
	}
	if sub.Out != "" {
		args = append(args, "-map", fmt.Sprintf("0:s:%d", sub.Index), "-f", "srt", sub.Out)
	}

	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", args...) // #nosec G204 -- argv only, no shell; paths come from the library walk
	stderr := &Tail{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// Convert while reading so a whole film is held once, as samples, not
	// twice (raw bytes plus samples).
	var pcm []int16
	if expect > 0 {
		pcm = make([]int16, 0, int(expect*SpeechRate)+SpeechRate)
	}
	buf := make([]byte, 1<<16)
	var readErr error
	for {
		// The buffer's size is even, so only the last read can split a sample.
		n, err := io.ReadFull(stdout, buf)
		if k, add := len(pcm), n/2; add > 0 {
			pcm = slices.Grow(pcm, add)[:k+add]
			_, _ = binary.Decode(buf[:2*add], binary.LittleEndian, pcm[k:])
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				readErr = err
			}
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		return nil, CmdError("ffmpeg", err, stderr)
	}
	if readErr != nil {
		return nil, readErr
	}
	return pcm, nil
}

// DecodeClip decodes a TTS clip to mono signed 16-bit at Rate, sped up by
// tempo (atempo, pitch kept), with leading and trailing silence trimmed. Half
// the size of float: a film's clips are all held until the mix is done.
func DecodeClip(ctx context.Context, path string, tempo float64) ([]int16, error) {
	args := []string{"-v", "error", "-i", path}
	if math.Abs(tempo-1) > TempoEpsilon {
		args = append(args, "-af", fmt.Sprintf("atempo=%.4f", tempo))
	}
	args = append(args, "-ac", "1", "-ar", strconv.Itoa(Rate), "-f", "s16le", "-")
	raw, err := run(ctx, 2*time.Minute, "ffmpeg", args...)
	if err != nil {
		return nil, err
	}
	clip := make([]int16, len(raw)/2)
	if _, err := binary.Decode(raw[:2*len(clip)], binary.LittleEndian, clip); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return Trim(clip), nil
}

// Trim drops the silence TTS engines pad clips with, keeping a 30 ms margin.
//
// Edge's clips carry about half a second at each end, which a lektor cannot
// spare when the lines come every two seconds. A trimmed clip is a copy: a
// subslice would keep the padded buffer alive for as long as the clip.
func Trim(clip []int16) []int16 {
	const threshold = 0.01 * 32768
	pad := int(0.03 * Rate)
	first, last := -1, -1
	for k, v := range clip {
		if math.Abs(float64(v)) > threshold {
			if first < 0 {
				first = k
			}
			last = k
		}
	}
	if first < 0 {
		return clip
	}
	a, b := max(first-pad, 0), min(last+pad+1, len(clip))
	if a == 0 && b == len(clip) {
		return clip
	}
	return slices.Clone(clip[a:b])
}

// run executes a command and returns its stdout; a failure carries the end of stderr.
func run(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- argv only, no shell; paths come from the library walk
	var stdout bytes.Buffer
	stderr := &Tail{}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return nil, CmdError(name, err, stderr)
	}
	return stdout.Bytes(), nil
}

// CmdError wraps a failed ffmpeg or ffprobe run with the end of its stderr.
func CmdError(name string, err error, stderr *Tail) error {
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("%s: %w: %s", name, err, msg)
	}
	return fmt.Errorf("%s: %w", name, err)
}

// Tail keeps the last few KB written to it: enough of ffmpeg's stderr to
// say what went wrong without holding a flood of warnings.
type Tail struct{ b []byte }

const tailSize = 4096

func (t *Tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > tailSize {
		t.b = append(t.b[:0], t.b[len(t.b)-tailSize:]...)
	}
	return len(p), nil
}

func (t *Tail) String() string { return string(t.b) }

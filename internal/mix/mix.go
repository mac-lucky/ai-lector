// Package mix lays the voice over the original audio, lowering it under every line.
//
// One streaming pass over the original track, decoded to float PCM by
// media.SpeechPCM: Go lowers it under every line and adds the voice, and
// ffmpeg encodes the result. The gain curve is computed from where the lines were placed, not
// from the voice's loudness, so the original drops to the same level for
// every line and comes back between them, the way a lektor mix sounds.
package mix

import (
	"bufio"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"slices"
	"strconv"

	"github.com/mac-lucky/ai-lector/internal/media"
	"github.com/mac-lucky/ai-lector/internal/schedule"
)

const (
	channels = media.TrackChannels
	chunk    = media.Rate // frames per read: one second, ~384 KB
)

// Options for one render.
type Options struct {
	Track    string  // the original track as media.SpeechPCM writes it: raw float32, channels at media.Rate
	Out      string  // output file; the extension picks the container (.mka, .m4a)
	Tag      string  // ISO 639-2 language tag of the track, e.g. "pol"
	Duck     float64 // gain of the original under a line, e.g. 0.3
	Ramp     float64 // seconds to fade down and back up
	VoiceRMS float64 // RMS level the voiced part of each clip is scaled to
	Start    float64 // where Track starts in the video (seconds), for a preview of one scene
}

// Point is one breakpoint of the ducking curve.
type Point struct{ T, Gain float64 }

// DuckCurve returns the gain curve's breakpoints; lines closer than ~0.7 s share one dip.
//
// Sharing a dip keeps the music from pumping up and down between two quick lines.
func DuckCurve(p []schedule.Placement, duck, ramp float64) []Point {
	const pre, post, join = 0.1, 0.2, 0.7
	type span struct{ a, b float64 }
	spans := make([]span, len(p))
	for i, pl := range p {
		spans[i] = span{pl.Start - pre, pl.Start + pl.Length + post}
	}
	slices.SortFunc(spans, func(x, y span) int {
		return cmp.Or(cmp.Compare(x.a, y.a), cmp.Compare(x.b, y.b))
	})
	// Dips closer than two ramps would overlap their ramps and the curve
	// would run backwards in time, so those are joined as well.
	gap := math.Max(join, 2*ramp)
	var merged []span
	for _, s := range spans {
		if n := len(merged); n > 0 && s.a-merged[n-1].b < gap {
			merged[n-1].b = math.Max(merged[n-1].b, s.b)
		} else {
			merged = append(merged, s)
		}
	}
	pts := make([]Point, 0, 4*len(merged))
	for _, s := range merged {
		pts = append(pts, Point{s.a - ramp, 1}, Point{s.a, duck}, Point{s.b, duck}, Point{s.b + ramp, 1})
	}
	return pts
}

// curve evaluates breakpoints for times that only move forward, linearly
// between points and at gain 1 outside them.
type curve struct {
	pts []Point
	j   int
}

func (c *curve) at(t float64) float64 {
	p := c.pts
	if len(p) == 0 || t < p[0].T || t > p[len(p)-1].T {
		return 1
	}
	for c.j+1 < len(p) && p[c.j+1].T <= t {
		c.j++
	}
	if c.j+1 == len(p) {
		return p[c.j].Gain
	}
	a, b := p[c.j], p[c.j+1]
	return a.Gain + (b.Gain-a.Gain)*(t-a.T)/(b.T-a.T)
}

// levelGain is the factor that brings a clip's voiced part, read as samples
// in [-1, 1), to targetRMS. Render applies it while mixing instead of holding
// a scaled copy of every clip.
func levelGain(clip []int16, targetRMS float64) float64 {
	var sum float64
	n := 0
	for _, s := range clip {
		if v := float64(s) / 32768; math.Abs(v) > 1e-3 {
			sum += v * v
			n++
		}
	}
	if n == 0 || sum == 0 {
		return 1
	}
	return targetRMS / math.Sqrt(sum/float64(n))
}

type voice struct {
	start int // frame in the decoded range
	clip  []int16
	gain  float32 // levelGain, and the step from 16-bit samples to float
}

// Render streams the original track, ducks it, adds the clips (clips[i]
// plays at placements[i].Start) and encodes AAC to opts.Out, tagged as the
// lektor.
func Render(ctx context.Context, opts Options, placements []schedule.Placement, clips [][]int16) error {
	src, err := os.Open(opts.Track)
	if err != nil {
		return fmt.Errorf("original track: %w", err)
	}
	defer func() { _ = src.Close() }()

	offset := max(opts.Start, 0)
	encArgs := []string{"-v", "error", "-y", "-f", "f32le", "-ar", strconv.Itoa(media.Rate),
		"-ac", strconv.Itoa(channels), "-i", "-",
		"-af", "alimiter=limit=0.97:level=false", "-c:a", "aac", "-b:a", "192k"}
	encArgs = append(encArgs, media.LektorTags("a:0", opts.Out, opts.Tag)...)
	encArgs = append(encArgs, opts.Out)

	n := min(len(placements), len(clips))
	voices := make([]voice, n)
	for i := range n {
		voices[i] = voice{
			start: int(math.Round((placements[i].Start - offset) * media.Rate)),
			clip:  clips[i],
			gain:  float32(levelGain(clips[i], opts.VoiceRMS) / 32768),
		}
	}
	slices.SortStableFunc(voices, func(x, y voice) int { return cmp.Compare(x.start, y.start) })
	duck := &curve{pts: DuckCurve(placements, opts.Duck, opts.Ramp)}

	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	enc := exec.CommandContext(ctx, "ffmpeg", encArgs...) // #nosec G204 -- argv only, no shell; paths come from the library walk
	encErr := &media.Tail{}
	enc.Stderr = encErr
	dst, err := enc.StdinPipe()
	if err != nil {
		return err
	}
	if err := enc.Start(); err != nil {
		return fmt.Errorf("start encoder: %w", err)
	}

	loopErr := stream(src, dst, offset, duck, voices)
	if loopErr != nil {
		// The encoder's partial output is not worth finishing.
		cancel()
	}
	_ = dst.Close()
	eErr := enc.Wait()
	if err := parent.Err(); err != nil {
		return err
	}
	// A failed write means the encoder quit first, and its stderr says why;
	// after a failed read the encoder's error is only the kill that followed.
	switch {
	case loopErr != nil && !errors.Is(loopErr, errWrite):
		return fmt.Errorf("mixing failed: %w", loopErr)
	case eErr != nil:
		return fmt.Errorf("mixing failed: %w", media.CmdError("encoder ffmpeg", eErr, encErr))
	case loopErr != nil:
		return fmt.Errorf("mixing failed: %w", loopErr)
	}
	return nil
}

// errWrite marks a write to the encoder that failed.
var errWrite = errors.New("write to encoder")

// stream mixes chunk by chunk, so memory stays at one chunk plus the clips
// whatever the film's length.
func stream(src io.Reader, dst io.Writer, offset float64, duck *curve, voices []voice) error {
	r := bufio.NewReaderSize(src, 1<<16)
	w := bufio.NewWriterSize(dst, 1<<16)
	frameBytes := channels * 4
	raw := make([]byte, chunk*frameBytes)
	samples := make([]float32, chunk*channels)
	next := 0
	var active []voice
	pos := 0 // frames written so far
	for {
		got, err := io.ReadFull(r, raw)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return err
		}
		frames := got / frameBytes
		if frames == 0 {
			break
		}
		s := samples[:frames*channels]
		if _, err := binary.Decode(raw, binary.LittleEndian, s); err != nil {
			return err
		}
		for f := range frames {
			g := float32(duck.at(offset + float64(pos+f)/media.Rate))
			if g != 1 {
				for ch := range channels {
					s[f*channels+ch] *= g
				}
			}
		}

		for next < len(voices) && voices[next].start < pos+frames {
			active = append(active, voices[next])
			next++
		}
		still := active[:0]
		for _, v := range active {
			a := max(v.start, pos)
			b := min(v.start+len(v.clip), pos+frames)
			for k := a; k < b; k++ {
				x := float32(v.clip[k-v.start]) * v.gain
				for ch := range channels {
					s[(k-pos)*channels+ch] += x
				}
			}
			if v.start+len(v.clip) > pos+frames {
				still = append(still, v)
			}
		}
		active = still

		for k, v := range s {
			s[k] = max(-1, min(1, v))
		}
		if _, err := binary.Encode(raw, binary.LittleEndian, s); err != nil {
			return err
		}
		if _, err := w.Write(raw[:frames*frameBytes]); err != nil {
			return fmt.Errorf("%w: %w", errWrite, err)
		}
		pos += frames
		if got < len(raw) {
			break
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("%w: %w", errWrite, err)
	}
	return nil
}

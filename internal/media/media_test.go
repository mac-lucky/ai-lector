package media

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mac-lucky/ai-lector/internal/lang"
)

var pl = lang.Get("pl")

func touch(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSidecarPrefersPlainPolish(t *testing.T) {
	dir := t.TempDir()
	video := touch(t, filepath.Join(dir, "Show - S01E01.mp4"))
	for _, n := range []string{"Show - S01E01.en.srt", "Show - S01E01.pl.forced.srt", "Show - S01E01.pl.hi.srt", "Show - S01E01.pl.srt"} {
		touch(t, filepath.Join(dir, n))
	}
	if got := filepath.Base(SidecarSubtitle(video, pl)); got != "Show - S01E01.pl.srt" {
		t.Fatalf("got %q", got)
	}
}

func TestSidecarFallsBackToHI(t *testing.T) {
	dir := t.TempDir()
	video := touch(t, filepath.Join(dir, "Film.mkv"))
	touch(t, filepath.Join(dir, "Film.pl.hi.srt"))
	if got := filepath.Base(SidecarSubtitle(video, pl)); got != "Film.pl.hi.srt" {
		t.Fatalf("got %q", got)
	}
}

func TestSidecarOtherLanguageAnyCase(t *testing.T) {
	dir := t.TempDir()
	video := touch(t, filepath.Join(dir, "Film.mkv"))
	for _, n := range []string{"Film.pl.srt", "Film.ENG.SDH.srt", "Film.Eng.srt", "Film.en.forced.srt"} {
		touch(t, filepath.Join(dir, n))
	}
	if got := filepath.Base(Sidecar(video, "en", "eng", "english")); got != "Film.Eng.srt" {
		t.Fatalf("got %q", got)
	}
	if got := filepath.Base(SidecarSubtitle(video, pl)); got != "Film.pl.srt" {
		t.Fatalf("Polish: got %q", got)
	}
}

func TestSidecarNoneWithoutPolish(t *testing.T) {
	dir := t.TempDir()
	video := touch(t, filepath.Join(dir, "Film.mkv"))
	touch(t, filepath.Join(dir, "Film.en.srt"))
	touch(t, filepath.Join(dir, "Film.srt"))
	if got := SidecarSubtitle(video, pl); got != "" {
		t.Fatalf("got %q", got)
	}
}

func info(audio ...[2]map[string]any) *Info {
	i := &Info{}
	for _, a := range audio {
		s := Stream{CodecType: "audio", Tags: map[string]string{}, Disposition: map[string]int{}}
		for k, v := range a[0] {
			s.Tags[k] = v.(string)
		}
		for k, v := range a[1] {
			s.Disposition[k] = v.(int)
		}
		i.Streams = append(i.Streams, s)
	}
	return i
}

func TestPolishAudioByLanguageOrTitle(t *testing.T) {
	none := map[string]any{}
	if !info([2]map[string]any{{"language": "eng"}, none}, [2]map[string]any{{"language": "pol"}, none}).HasAudioIn(pl) {
		t.Error("pol language not seen")
	}
	if !info([2]map[string]any{{"language": "und", "title": "Lektor PL"}, none}).HasAudioIn(pl) {
		t.Error("Lektor title not seen")
	}
	if info([2]map[string]any{{"language": "eng"}, none}).HasAudioIn(pl) {
		t.Error("English taken for Polish")
	}
}

func TestPolishAudioDubbingNeedsPolishContext(t *testing.T) {
	none := map[string]any{}
	for _, tc := range []struct {
		tags map[string]any
		want bool
	}{
		{map[string]any{"language": "eng", "title": "English Dubbing"}, false},
		{map[string]any{"language": "ger", "title": "Diplomat dubbing"}, false},
		{map[string]any{"title": "Dubbing"}, true},
		{map[string]any{"language": "eng", "title": "Dubbing PL"}, true},
		{map[string]any{"language": "eng", "title": "Polski dubbing"}, true},
		{map[string]any{"language": "eng", "title": "Lektor"}, true},
	} {
		if got := info([2]map[string]any{tc.tags, none}).HasAudioIn(pl); got != tc.want {
			t.Errorf("%v: got %v", tc.tags, got)
		}
	}
}

func TestOriginalAudioPrefersDefaultNonPolish(t *testing.T) {
	i := info(
		[2]map[string]any{{"language": "pol"}, {"default": 1}},
		[2]map[string]any{{"language": "eng"}, {}},
		[2]map[string]any{{"language": "jpn"}, {"default": 1}},
	)
	if got := i.OriginalAudio(pl); got != 2 {
		t.Fatalf("got %d", got)
	}
	if got := info([2]map[string]any{{"language": "pol"}, {}}).OriginalAudio(pl); got != -1 {
		t.Fatalf("only Polish: got %d", got)
	}
}

func TestEmbeddedSubtitleSkipsForcedAndImage(t *testing.T) {
	i := &Info{Streams: []Stream{
		{CodecType: "audio"},
		{CodecType: "subtitle", CodecName: "subrip", Tags: map[string]string{"language": "pol"}, Disposition: map[string]int{"forced": 1}},
		{CodecType: "subtitle", CodecName: "hdmv_pgs_subtitle", Tags: map[string]string{"language": "pol"}},
		{CodecType: "subtitle", CodecName: "subrip", Tags: map[string]string{"language": "pol"}},
	}}
	if got := i.EmbeddedSubtitle(pl); got != 2 {
		t.Fatalf("got %d", got)
	}
}

func TestTrimKeepsMargin(t *testing.T) {
	clip := make([]int16, Rate)
	for k := 20000; k < 21000; k++ {
		clip[k] = 16384
	}
	out := Trim(clip)
	pad := int(0.03 * Rate)
	if len(out) != 1000+2*pad {
		t.Fatalf("len %d", len(out))
	}
	if silent := make([]int16, 10); len(Trim(silent)) != 10 {
		t.Fatal("silence should be left alone")
	}
	// A copy, so the clip does not keep the padded buffer alive.
	out[0] = 1
	if clip[20000-pad] == 1 {
		t.Fatal("trimmed clip shares the padded buffer")
	}
}

func needFFmpeg(t *testing.T) {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
}

// tone writes a short test video: a 440 Hz English track and a silent Polish one.
func tone(t *testing.T, seconds string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "in.mka")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration="+seconds,
		"-t", seconds, "-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono",
		"-map", "0:a", "-map", "1:a", "-c:a", "pcm_s16le",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=pol", "-metadata:s:a:1", "title=Lektor",
		path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make tone: %v: %s", err, out)
	}
	return path
}

func TestProbeAndSpeechPCM(t *testing.T) {
	needFFmpeg(t)
	ctx := context.Background()
	video := tone(t, "2")
	i, err := Probe(ctx, video)
	if err != nil {
		t.Fatal(err)
	}
	if d := i.Duration(); d < 1.9 || d > 2.1 {
		t.Fatalf("duration %v", d)
	}
	if !i.HasAudioIn(pl) || i.OriginalAudio(pl) != 0 {
		t.Fatalf("polish %v original %d", i.HasAudioIn(pl), i.OriginalAudio(pl))
	}
	pcm, err := SpeechPCM(ctx, video, 0, 0.5, 1, 0, "", Subtitle{})
	if err != nil {
		t.Fatal(err)
	}
	if d := len(pcm) - SpeechRate; d < -50 || d > 50 {
		t.Fatalf("got %d samples for one second", len(pcm))
	}
	var peak int16
	for _, v := range pcm {
		peak = max(peak, v)
	}
	if peak < 1000 {
		t.Fatalf("tone missing, peak %d", peak)
	}
	if _, err := SpeechPCM(ctx, video, 5, 0, 0, 0, "", Subtitle{}); err == nil {
		t.Fatal("missing stream should fail")
	}
	// The size hint changes the buffer, not what is decoded.
	whole, err := SpeechPCM(ctx, video, 0, 0, 0, i.Duration(), "", Subtitle{})
	if err != nil {
		t.Fatal(err)
	}
	grown, err := SpeechPCM(ctx, video, 0, 0, 0, 0, "", Subtitle{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(whole, grown) || len(whole) != 2*SpeechRate {
		t.Fatalf("with hint %d samples, without %d", len(whole), len(grown))
	}
	if cap(whole) > len(whole)+SpeechRate {
		t.Fatalf("hint of %.1f s reserved %d samples for %d", i.Duration(), cap(whole), len(whole))
	}
}

// TestSpeechPCMKeepsTrackDelay: an audio track that starts 1 s into the video
// decodes to the video's whole timeline, with the gap as silence.
func TestSpeechPCMKeepsTrackDelay(t *testing.T) {
	needFFmpeg(t)
	ctx := context.Background()
	video := filepath.Join(t.TempDir(), "late.mkv")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=25:duration=6",
		"-itsoffset", "1", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=5",
		"-map", "0:v", "-map", "1:a", "-c:v", "mpeg4", "-c:a", "flac", video)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make video: %v: %s", err, out)
	}
	peak := func(pcm []int16) (p int16) {
		for _, v := range pcm {
			p = max(p, v)
		}
		return p
	}
	track := filepath.Join(t.TempDir(), "track.f32")
	pcm, err := SpeechPCM(ctx, video, 0, 0, 0, 6, track, Subtitle{})
	if err != nil {
		t.Fatal(err)
	}
	if d := len(pcm) - 6*SpeechRate; d < -50 || d > 50 {
		t.Fatalf("got %.3f s for a 6 s timeline", float64(len(pcm))/SpeechRate)
	}
	if lead, tone := peak(pcm[:SpeechRate*9/10]), peak(pcm[SpeechRate*11/10:]); lead > 10 || tone < 1000 {
		t.Fatalf("peak %d before the track starts, %d after", lead, tone)
	}
	// The track copy is the same timeline, in stereo at the mixer's rate.
	copyPeak := func(from, to float64) (p float32) {
		frames := readTrack(t, track)
		for _, v := range frames[int(from*Rate)*TrackChannels : int(to*Rate)*TrackChannels] {
			p = max(p, v)
		}
		return p
	}
	if secs := float64(len(readTrack(t, track))) / TrackChannels / Rate; math.Abs(secs-6) > 0.01 {
		t.Fatalf("track copy lasts %.3f s for a 6 s timeline", secs)
	}
	if lead, tone := copyPeak(0, 0.9), copyPeak(1.1, 5.9); lead > 0.001 || tone < 0.05 {
		t.Fatalf("track copy: peak %.4f before the track starts, %.4f after", lead, tone)
	}
	// A window across the start keeps the gap too, in both.
	pcm, err = SpeechPCM(ctx, video, 0, 0.5, 1, 0, track, Subtitle{})
	if err != nil {
		t.Fatal(err)
	}
	if lead, tone := peak(pcm[:SpeechRate*4/10]), peak(pcm[SpeechRate*6/10:]); lead > 10 || tone < 1000 {
		t.Fatalf("window: peak %d before the track starts, %d after", lead, tone)
	}
	if secs := float64(len(readTrack(t, track))) / TrackChannels / Rate; math.Abs(secs-1) > 0.01 {
		t.Fatalf("window track copy lasts %.3f s", secs)
	}
	if lead, tone := copyPeak(0, 0.4), copyPeak(0.6, 1); lead > 0.001 || tone < 0.05 {
		t.Fatalf("window track copy: peak %.4f before the track starts, %.4f after", lead, tone)
	}
}

func readTrack(t *testing.T, path string) []float32 {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]float32, len(raw)/4)
	if _, err := binary.Decode(raw, binary.LittleEndian, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDecodeClipAppliesTempo(t *testing.T) {
	needFFmpeg(t)
	ctx := context.Background()
	clip := filepath.Join(t.TempDir(), "clip.wav")
	// 0.5 s of silence, 1 s of tone, 0.5 s of silence: what a TTS engine returns.
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=300:sample_rate=24000:duration=1",
		"-af", "adelay=500,apad=pad_dur=0.5", clip)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make clip: %v: %s", err, out)
	}
	plain, err := DecodeClip(ctx, clip, 1)
	if err != nil {
		t.Fatal(err)
	}
	fast, err := DecodeClip(ctx, clip, 1.25)
	if err != nil {
		t.Fatal(err)
	}
	secs := float64(len(plain)) / Rate
	if secs < 1.0 || secs > 1.1 {
		t.Fatalf("trimmed clip lasts %.3f s", secs)
	}
	if r := float64(len(plain)) / float64(len(fast)); r < 1.2 || r > 1.3 {
		t.Fatalf("tempo 1.25 shortened by %.3f", r)
	}
}

func TestExtractSubtitle(t *testing.T) {
	needFFmpeg(t)
	dir := t.TempDir()
	srt := filepath.Join(dir, "in.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,500 --> 00:00:01,500\nCześć\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(dir, "in.mkv")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y", "-t", "2", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono",
		"-i", srt, "-map", "0:a", "-map", "1:s", "-c:a", "pcm_s16le", "-c:s", "srt", "-metadata:s:s:0", "language=pol", video)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make video: %v: %s", err, out)
	}
	i, err := Probe(context.Background(), video)
	if err != nil {
		t.Fatal(err)
	}
	idx := i.EmbeddedSubtitle(pl)
	if idx != 0 {
		t.Fatalf("subtitle index %d", idx)
	}
	dst := filepath.Join(dir, "out.srt")
	if err := ExtractSubtitle(context.Background(), video, idx, dst); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || !strings.Contains(string(data), "Cześć") {
		t.Fatalf("extracted %q, %v", data, err)
	}

	// The audio decode extracts it too, in the same read, with its own times.
	both := filepath.Join(dir, "both.srt")
	pcm, err := SpeechPCM(context.Background(), video, 0, 0, 0, 2, "", Subtitle{Index: idx, Out: both})
	if err != nil || len(pcm) < SpeechRate {
		t.Fatalf("decode with subtitle: %d samples, %v", len(pcm), err)
	}
	if data, err := os.ReadFile(both); err != nil || !strings.Contains(string(data), "00:00:00,500 --> 00:00:01,500\nCześć") {
		t.Fatalf("extracted with the decode %q, %v", data, err)
	}
	// A window would cut and shift it.
	if _, err := SpeechPCM(context.Background(), video, 0, 0.5, 1, 0, "", Subtitle{Index: idx, Out: both}); err == nil {
		t.Fatal("a window's decode extracted the subtitle")
	}
}

// TestAnotherLanguage: with LANGUAGE=ru the Russian sidecar, track and
// subtitle count, and Polish ones are just other languages.
func TestAnotherLanguage(t *testing.T) {
	ru := lang.Get("ru")
	dir := t.TempDir()
	video := touch(t, filepath.Join(dir, "Film.mkv"))
	for _, n := range []string{"Film.pl.srt", "Film.rus.srt"} {
		touch(t, filepath.Join(dir, n))
	}
	if got := filepath.Base(SidecarSubtitle(video, ru)); got != "Film.rus.srt" {
		t.Errorf("sidecar %q", got)
	}
	none := map[string]any{}
	polish := info([2]map[string]any{{"language": "pol", "title": "Lektor PL"}, none}, [2]map[string]any{{"language": "eng"}, none})
	if polish.HasAudioIn(ru) || polish.OriginalAudio(ru) != 1 {
		t.Errorf("a Polish lektor counted as Russian audio, original %d", polish.OriginalAudio(ru))
	}
	if !info([2]map[string]any{{"language": "rus"}, none}).HasAudioIn(ru) ||
		!info([2]map[string]any{{"title": "Русский"}, none}).HasAudioIn(ru) {
		t.Error("Russian audio not seen")
	}
	subs := &Info{Streams: []Stream{
		{CodecType: "subtitle", CodecName: "subrip", Tags: map[string]string{"language": "pol"}},
		{CodecType: "subtitle", CodecName: "subrip", Tags: map[string]string{"language": "rus"}},
	}}
	if got := subs.EmbeddedSubtitle(ru); got != 1 {
		t.Errorf("embedded %d", got)
	}
}

package mix

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mac-lucky/ai-lektor/internal/media"
	"github.com/mac-lucky/ai-lektor/internal/schedule"
)

func TestCloseLinesShareOneDip(t *testing.T) {
	p := []schedule.Placement{{Start: 10, Tempo: 1, Length: 1}, {Start: 11.5, Tempo: 1, Length: 1}}
	pts := DuckCurve(p, 0.3, 0.15)
	if len(pts) != 4 {
		t.Fatalf("%d points", len(pts))
	}
	c := &curve{pts: pts}
	if g := c.at(11.3); g != 0.3 {
		t.Fatalf("gain %v between close lines", g)
	}
}

func TestFarLinesGetSeparateDips(t *testing.T) {
	p := []schedule.Placement{{Start: 10, Tempo: 1, Length: 1}, {Start: 20, Tempo: 1, Length: 1}}
	pts := DuckCurve(p, 0.3, 0.15)
	if len(pts) != 8 {
		t.Fatalf("%d points", len(pts))
	}
	if g := (&curve{pts: pts}).at(15); g != 1 {
		t.Fatalf("gain %v between far lines", g)
	}
	for i := 1; i < len(pts); i++ {
		if pts[i].T < pts[i-1].T {
			t.Fatalf("curve runs backwards at %d: %v", i, pts)
		}
	}
}

func TestLongRampsStayInOrder(t *testing.T) {
	p := []schedule.Placement{{Start: 10, Tempo: 1, Length: 1}, {Start: 12, Tempo: 1, Length: 1}}
	pts := DuckCurve(p, 0.3, 0.6)
	for i := 1; i < len(pts); i++ {
		if pts[i].T < pts[i-1].T {
			t.Fatalf("curve runs backwards at %d: %v", i, pts)
		}
	}
}

func TestCurveRamps(t *testing.T) {
	c := &curve{pts: []Point{{1, 1}, {2, 0.3}, {3, 0.3}, {4, 1}}}
	for _, tc := range []struct{ t, want float64 }{{0, 1}, {1.5, 0.65}, {2.5, 0.3}, {3.5, 0.65}, {4, 1}, {9, 1}} {
		if g := c.at(tc.t); math.Abs(g-tc.want) > 1e-9 {
			t.Errorf("at(%v) = %v, want %v", tc.t, g, tc.want)
		}
	}
}

func TestLevelGainSetsVoicedRMS(t *testing.T) {
	// Half silence, which must not pull the measured level down.
	clip := make([]int16, 2000)
	for i := 1000; i < 2000; i++ {
		clip[i] = 16384 // 0.5
	}
	if g := levelGain(clip, 0.1); math.Abs(g*0.5-0.1) > 1e-9 {
		t.Fatalf("gain %v", g)
	}
	if g := levelGain(make([]int16, 10), 0.1); g != 1 {
		t.Fatalf("silent clip: gain %v", g)
	}
}

// TestRender mixes one clip into a 4 s stereo tone and checks the result
// lasts as long and is quieter under the clip, where the original is ducked.
func TestRender(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	track := writeTone(t, filepath.Join(dir, "in.f32"), 4)
	// A faint voice, so the duck dominates what changes under it.
	clip := make([]int16, media.Rate) // 1 s
	for i := range clip {
		clip[i] = int16(0.02 * 32768 * math.Sin(2*math.Pi*300*float64(i)/media.Rate))
	}
	p := []schedule.Placement{{Start: 2, Tempo: 1, Length: 1}}

	for _, ext := range []string{".mka", ".m4a"} {
		out := filepath.Join(dir, "out"+ext)
		opts := Options{Track: track, Out: out, Tag: "pol", Duck: 0.3, Ramp: 0.15, VoiceRMS: 0.01}
		if err := Render(context.Background(), opts, p, [][]int16{clip}); err != nil {
			t.Fatal(err)
		}
		pcm := decode(t, out)
		if secs := float64(len(pcm)) / media.Rate; math.Abs(secs-4) > 0.1 {
			t.Fatalf("%s lasts %.3f s", ext, secs)
		}
		before, under := rms(pcm, 0.5, 1.5), rms(pcm, 2.2, 2.9)
		if under > before*0.5 {
			t.Fatalf("%s not ducked: rms %.4f before, %.4f under the clip", ext, before, under)
		}
		tags, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0",
			"-show_entries", "stream_tags=language,title,handler_name", "-of", "default=nw=1", out).Output()
		if err != nil {
			t.Fatal(err)
		}
		if s := string(tags); !strings.Contains(s, "pol") || !strings.Contains(s, "Lektor AI") {
			t.Fatalf("%s tags: %q", ext, s)
		}
	}

	// A window's track (SpeechPCM decoded 2 s from 1.5 s) renders as long as
	// it is, with the clip at its place in the video.
	out := filepath.Join(dir, "window.mka")
	window := writeTone(t, filepath.Join(dir, "window.f32"), 2)
	opts := Options{Track: window, Out: out, Duck: 0.3, Ramp: 0.15, VoiceRMS: 0.01, Start: 1.5}
	if err := Render(context.Background(), opts, p, [][]int16{clip}); err != nil {
		t.Fatal(err)
	}
	pcm := decode(t, out)
	if secs := float64(len(pcm)) / media.Rate; math.Abs(secs-2) > 0.1 {
		t.Fatalf("window lasts %.3f s", secs)
	}
	if before, under := rms(pcm, 0, 0.3), rms(pcm, 0.7, 1.4); under > before*0.5 {
		t.Fatalf("window not ducked at the clip: %.4f vs %.4f", before, under)
	}

	opts = Options{Track: filepath.Join(dir, "none.f32"), Out: filepath.Join(dir, "bad.mka"), Duck: 0.3}
	if err := Render(context.Background(), opts, nil, nil); err == nil || !strings.Contains(err.Error(), "original track") {
		t.Fatalf("missing track: err = %v", err)
	}

	// An encoder that cannot write fails with its reason, instead of hanging.
	opts = Options{Track: track, Out: filepath.Join(dir, "no", "such", "dir.mka"), Duck: 0.3}
	if err := Render(context.Background(), opts, nil, nil); err == nil || !strings.Contains(err.Error(), "encoder ffmpeg") {
		t.Fatalf("unwritable output: err = %v", err)
	}

	// A track that cannot be read fails with the read error, not the kill of the encoder that follows.
	opts = Options{Track: dir, Out: filepath.Join(dir, "unread.mka"), Duck: 0.3}
	if err := Render(context.Background(), opts, nil, nil); err == nil || strings.Contains(err.Error(), "encoder ffmpeg") {
		t.Fatalf("unreadable track: err = %v", err)
	}
}

// TestRenderKeepsTrackDelay: an original track that starts 1 s into the video
// renders to the video's whole timeline, so the lektor lines up with the
// picture: SpeechPCM's copy keeps the delay, and Render plays it as is.
func TestRenderKeepsTrackDelay(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	video := filepath.Join(dir, "late.mkv")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=25:duration=4",
		"-itsoffset", "1", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=3",
		"-map", "0:v", "-map", "1:a", "-ac", "2", "-c:v", "mpeg4", "-c:a", "flac", video)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make video: %v: %s", err, out)
	}
	track := filepath.Join(dir, "track.f32")
	if _, err := media.SpeechPCM(context.Background(), video, 0, 0, 0, 4, track, media.Subtitle{}); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.mka")
	if err := Render(context.Background(), Options{Track: track, Out: out, Duck: 0.3}, nil, nil); err != nil {
		t.Fatal(err)
	}
	pcm := decode(t, out)
	if secs := float64(len(pcm)) / media.Rate; math.Abs(secs-4) > 0.1 {
		t.Fatalf("lasts %.3f s for a 4 s timeline", secs)
	}
	if lead, tone := rms(pcm, 0.1, 0.8), rms(pcm, 1.5, 2.5); lead > 0.01 || tone < 0.05 {
		t.Fatalf("rms %.4f before the track starts, %.4f after", lead, tone)
	}
}

// writeTone writes a 440 Hz stereo tone as raw float32 at media.Rate, the
// track format Render reads.
func writeTone(t *testing.T, path string, seconds int) string {
	t.Helper()
	frames := seconds * media.Rate
	pcm := make([]float32, frames*channels)
	for i := range frames {
		v := float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/media.Rate))
		for ch := range channels {
			pcm[i*channels+ch] = v
		}
	}
	raw, err := binary.Append(nil, binary.LittleEndian, pcm)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func decode(t *testing.T, path string) []float32 {
	t.Helper()
	raw, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-ac", "1", "-ar", "48000", "-f", "f32le", "-").Output()
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	out := make([]float32, len(raw)/4)
	if _, err := binary.Decode(raw, binary.LittleEndian, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func rms(pcm []float32, from, to float64) float64 {
	a, b := int(from*media.Rate), min(int(to*media.Rate), len(pcm))
	var sum float64
	for _, v := range pcm[a:b] {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(b-a))
}

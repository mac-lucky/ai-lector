package media

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mac-lucky/ai-lektor/internal/lang"
)

func ffmpeg(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", append([]string{"-v", "error", "-y"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v: %v: %s", args, err, out)
	}
}

// testVideo writes 3 s of picture with one English AAC track, in the
// container dst's extension picks.
func testVideo(t *testing.T, dst string) string {
	t.Helper()
	ffmpeg(t, "-f", "lavfi", "-i", "testsrc=size=320x240:rate=25:duration=3",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=3",
		"-map", "0:v", "-map", "1:a", "-c:v", "mpeg4", "-c:a", "aac",
		"-metadata:s:a:0", "language=eng", dst)
	return dst
}

func TestLektorTags(t *testing.T) {
	if got := strings.Join(LektorTags("a:2", "/m/Film.mkv", "pol"), " "); got != "-metadata:s:a:2 language=pol -metadata:s:a:2 title=Lektor AI" {
		t.Errorf("mkv: %q", got)
	}
	if got := strings.Join(LektorTags("a:0", "/m/Film.M4V", "pol"), " "); !strings.HasSuffix(got, "-metadata:s:a:0 handler_name=Lektor AI") {
		t.Errorf("m4v: %q", got)
	}
}

func TestRemuxAddsLektorLast(t *testing.T) {
	needFFmpeg(t)
	ctx := context.Background()
	dir := t.TempDir()
	track := filepath.Join(dir, "lektor.mka")
	ffmpeg(t, "-f", "lavfi", "-i", "sine=frequency=300:sample_rate=48000:duration=3", "-c:a", "aac", track)

	for _, ext := range []string{".mkv", ".mp4"} {
		video := testVideo(t, filepath.Join(dir, "in"+ext))
		info, err := Probe(ctx, video)
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(dir, "out"+ext)
		if err := Remux(ctx, video, track, dst, "rus", info); err != nil {
			t.Fatal(err)
		}
		got, err := Probe(ctx, dst)
		if err != nil {
			t.Fatal(err)
		}
		audio := got.streams("audio")
		if len(got.streams("video")) != 1 || len(audio) != 2 || audio[0].lang() != "eng" {
			t.Fatalf("%s streams: %+v", ext, got.Streams)
		}
		// MP4 keeps the name only as the handler.
		l := audio[1]
		named := l.Tags["title"] == LektorTitle || l.Tags["handler_name"] == LektorTitle
		if l.lang() != "rus" || !named || l.Disposition["default"] != 0 || !got.HasAudioIn(lang.Get("ru")) {
			t.Fatalf("%s lektor stream: %+v", ext, l)
		}
	}

	// A failed remux leaves no part file, not even one from an earlier run.
	dst := touch(t, filepath.Join(dir, "stale.mkv"))
	if err := Remux(ctx, filepath.Join(dir, "missing.mkv"), track, dst, "pol", &Info{}); err == nil {
		t.Fatal("missing video should fail")
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("part file left: %v", err)
	}
}

func TestPreviewVideo(t *testing.T) {
	needFFmpeg(t)
	if out, _ := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output(); !bytes.Contains(out, []byte("libx264")) {
		t.Skip("ffmpeg has no libx264")
	}
	ctx := context.Background()
	dir := t.TempDir()
	video := testVideo(t, filepath.Join(dir, "in.mkv"))
	scene := filepath.Join(dir, "scene.mka")
	ffmpeg(t, "-f", "lavfi", "-i", "sine=frequency=300:sample_rate=48000:duration=1", "-c:a", "aac", scene)

	dst := filepath.Join(dir, "preview.mp4")
	if err := PreviewVideo(ctx, video, scene, 1, 1, dst); err != nil {
		t.Fatal(err)
	}
	info, err := Probe(ctx, dst)
	if err != nil {
		t.Fatal(err)
	}
	v, a := info.streams("video"), info.streams("audio")
	if len(v) != 1 || v[0].CodecName != "h264" || len(a) != 1 || a[0].CodecName != "aac" {
		t.Fatalf("streams: %+v", info.Streams)
	}
	if d := info.Duration(); d < 0.9 || d > 1.2 {
		t.Fatalf("lasts %.3f s", d)
	}
	height, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=height", "-of", "csv=p=0", dst).Output()
	if err != nil || strings.TrimSpace(string(height)) != "720" {
		t.Fatalf("height %q, %v", height, err)
	}
}

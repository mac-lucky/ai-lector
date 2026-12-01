package media

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LektorTitle names a lektor track, wherever one is written.
const LektorTitle = "Lektor AI"

// LektorTags is the ffmpeg arguments that tag stream spec (e.g. "a:2") of
// output dst as the lektor track, in language tag (ISO 639-2, e.g. "pol").
func LektorTags(spec, dst, tag string) []string {
	key := "-metadata:s:" + spec
	args := []string{key, "language=" + tag, key, "title=" + LektorTitle}
	// The MP4 muxer drops a stream title; players read the handler name instead.
	switch strings.ToLower(filepath.Ext(dst)) {
	case ".mp4", ".m4v", ".m4a", ".mov":
		args = append(args, key, "handler_name="+LektorTitle)
	}
	return args
}

// Remux writes dst: every stream of video, copied, plus track's audio as the
// last audio stream, not default and tagged as the lektor in language tag.
// info is video's Probe result. dst is removed on failure; renaming it over
// video is the caller's move.
func Remux(ctx context.Context, video, track, dst, tag string, info *Info) error {
	a := fmt.Sprintf("a:%d", len(info.streams("audio")))
	args := []string{
		"-v", "error", "-y", "-i", video, "-i", track,
		"-map", "0", "-map", "1:a", "-c", "copy",
		"-disposition:" + a, "0",
	}
	args = append(args, LektorTags(a, dst, tag)...)
	if _, err := run(ctx, 2*time.Hour, "ffmpeg", append(args, dst)...); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

// PreviewVideo writes dst: a 720p H.264 mp4 of video's [start, start+length)
// with audio's first track. audio is the scene's own render, beginning at
// start, so only the video is seeked.
func PreviewVideo(ctx context.Context, video, audio string, start, length float64, dst string) error {
	_, err := run(ctx, time.Hour, "ffmpeg",
		"-v", "error", "-y", "-ss", fmt.Sprintf("%.3f", start), "-t", fmt.Sprintf("%.3f", length),
		"-i", video, "-i", audio, "-map", "0:v:0", "-map", "1:a:0",
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "26", "-vf", "scale=-2:720",
		"-c:a", "copy", dst)
	return err
}

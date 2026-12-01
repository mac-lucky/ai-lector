package pipeline

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mac-lucky/ai-lektor/internal/config"
	"github.com/mac-lucky/ai-lektor/internal/lang"
	"github.com/mac-lucky/ai-lektor/internal/media"
	"github.com/mac-lucky/ai-lektor/internal/subs"
	"github.com/mac-lucky/ai-lektor/internal/tts"
	"github.com/mac-lucky/ai-lektor/internal/vad"
)

var pl = lang.Get("pl")

type fakeBackend struct{ appliesRate bool }

func (fakeBackend) Name() string                                  { return "fake" }
func (fakeBackend) Ext() string                                   { return "wav" }
func (b fakeBackend) AppliesRate() bool                           { return b.appliesRate }
func (fakeBackend) Available(context.Context) bool                { return true }
func (fakeBackend) Synth(context.Context, string) ([]byte, error) { return nil, nil }
func (fakeBackend) Identity() string                              { return "fake" }

var _ tts.Backend = fakeBackend{}

func TestPaths(t *testing.T) {
	if got := SidecarPath("/tv/Show - S01E01.mkv", pl); got != "/tv/Show - S01E01.pl.lektor.mka" {
		t.Errorf("SidecarPath = %q", got)
	}
	a, b := partPath("/tv/Show.pl.lektor.mka"), partPath("/tv/Show.pl.lektor.mka")
	for _, got := range []string{a, b} {
		if !strings.HasPrefix(got, "/tv/Show.pl.lektor.lektor-part.") || filepath.Ext(got) != ".mka" || !IsTemp(filepath.Base(got)) {
			t.Errorf("partPath = %q", got)
		}
	}
	// Two writers of one target (Movie.mkv and Movie.mp4 share a sidecar) never share a temp file.
	if a == b {
		t.Errorf("partPath gave %q twice", a)
	}
	// The preview must not end like a sidecar, or a run would take it for one.
	if got := previewPath("/m/Film.mp4"); strings.HasSuffix(got, SidecarSuffix(pl)) || got != "/m/Film.lektor-preview.mka" {
		t.Errorf("previewPath = %q", got)
	}
}

func TestWorkDirIsPerVideo(t *testing.T) {
	cfg := config.Config{WorkDir: "/tmp/w"}
	a, b := workDir(cfg, "/m/a.mkv", false), workDir(cfg, "/m/b.mkv", false)
	if a == b || a != workDir(cfg, "/m/a.mkv", false) {
		t.Errorf("work dirs not stable and distinct: %q %q", a, b)
	}
	// A `file` run beside the daemon never shares the daemon's scratch.
	if byHand := workDir(cfg, "/m/a.mkv", true); byHand == a || filepath.Base(byHand) != filepath.Base(a) {
		t.Errorf("by-hand work dir = %q", byHand)
	}
	if filepath.Dir(a) != "/tmp/w" || len(filepath.Base(a)) != 16 {
		t.Errorf("workDir = %q", a)
	}
	if filepath.Base(a) == filepath.Base(ClipsDir(cfg)) {
		t.Error("work dir collides with the clip cache")
	}
}

func TestWindowAndShift(t *testing.T) {
	cues := []subs.Cue{{Start: 5, End: 7, Text: "a"}, {Start: 9, End: 12, Text: "b"}, {Start: 20, End: 22, Text: "c"}, {Start: 29, End: 31, Text: "d"}}
	got := window(cues, 9, 21)
	if len(got) != 2 || got[0].Text != "b" || got[1].Text != "c" {
		t.Fatalf("window = %+v", got)
	}
	moved := shift(got, -9)
	if moved[0].Start != 0 || moved[1].End != 13 || got[0].Start != 9 {
		t.Errorf("shift = %+v, original %+v", moved, got)
	}
}

func TestDropEmpty(t *testing.T) {
	cues := []subs.Cue{{Text: "a"}, {Text: "b"}, {Text: "c"}}
	gotCues, gotTexts := dropEmpty(cues, []string{"jeden", "  ", "trzy"})
	if len(gotCues) != 2 || gotCues[1].Text != "c" || !slices.Equal(gotTexts, []string{"jeden", "trzy"}) {
		t.Errorf("dropEmpty = %+v %v", gotCues, gotTexts)
	}
}

// tone is n mask frames of a constant sample value.
func tone(frames int, value int16) []int16 {
	pcm := make([]int16, frames*media.SpeechRate/vad.Hz)
	for i := range pcm {
		pcm[i] = value
	}
	return pcm
}

func TestVoiceLevel(t *testing.T) {
	const fallback = 0.12
	// Speech at RMS 0.1 is matched at 0.16; the silent frames do not count.
	pcm := append(tone(10, 3277), tone(10, 0)...)
	mask := make([]bool, 20)
	for i := range 10 {
		mask[i] = true
	}
	if got := voiceLevel(pcm, mask, fallback); math.Abs(got-0.16) > 0.001 {
		t.Errorf("voiceLevel = %v, want 0.16", got)
	}
	if got := voiceLevel(tone(5, 32000), []bool{true, true, true, true, true}, fallback); got != 0.2 {
		t.Errorf("loud speech = %v, want the 0.2 ceiling", got)
	}
	if got := voiceLevel(tone(5, 30), []bool{true, true, true, true, true}, fallback); got != 0.04 {
		t.Errorf("quiet speech = %v, want the 0.04 floor", got)
	}
	if got := voiceLevel(tone(5, 3277), make([]bool, 5), fallback); got != fallback {
		t.Errorf("no speech = %v, want the fallback", got)
	}
	// A mask longer than the audio stops at the audio's end.
	if got := voiceLevel(tone(2, 3277), []bool{true, true, true, true}, fallback); math.Abs(got-0.16) > 0.001 {
		t.Errorf("short audio = %v", got)
	}
}

func TestBaseTempo(t *testing.T) {
	cfg := config.Config{TTSRate: 1.2}
	if got := baseTempo(fakeBackend{appliesRate: true}, cfg); got != 1 {
		t.Errorf("engine applies the rate: %v, want 1", got)
	}
	if got := baseTempo(fakeBackend{appliesRate: false}, cfg); got != 1.2 {
		t.Errorf("engine ignores the rate: %v, want 1.2", got)
	}
}

func TestErrorKinds(t *testing.T) {
	cause := errors.New("connection refused")
	var err error = &TTSError{Err: cause}
	var te *TTSError
	if !errors.As(err, &te) || !errors.Is(err, cause) {
		t.Error("TTSError does not unwrap to its cause")
	}
	var skip *SkipError
	if errors.As(err, &skip) {
		t.Error("a TTS error is not a skip")
	}
}

// Every unreadable clip is named in the error, once each, so one attempt
// clears them all, and left for the caller to delete once no video holds
// it: another video may share the line.
func TestDecodeClipsNamesUnreadableClips(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	var bad []string
	for _, n := range []string{"a.wav", "b.wav"} {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, []byte("not audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		bad = append(bad, p)
	}
	paths := []string{bad[0], bad[1], bad[0]} // a line read twice
	clips := make([][]int16, len(paths))
	err := decodeClips(context.Background(), paths, clips, all(len(paths)), func(int) float64 { return 1 })
	var te *TTSError
	if !errors.As(err, &te) || !slices.Equal(te.Clips, bad) {
		t.Fatalf("err = %v, want a TTSError naming both clips once", err)
	}
	for _, p := range bad {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("decodeClips deleted a clip it does not know is unheld: %v", err)
		}
	}
}

// countingBackend answers every line with a clip-sized blob and counts the lines asked for.
type countingBackend struct {
	fakeBackend
	mu    sync.Mutex
	asked []string
}

func (b *countingBackend) Synth(_ context.Context, text string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asked = append(b.asked, text)
	return make([]byte, 1000), nil
}

// TestEarlySynthesis: the lines synthesized before the sync are not asked for
// again, and once the real request holds what the track needs, a clip only
// the early texts used is deleted while the shared ones stay.
func TestEarlySynthesis(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	b := &countingBackend{}
	early := startEarly(ctx, b, []string{"Tak.", "", "Nie wiem"}, dir, 2)
	if err := early.wait(); err != nil {
		t.Fatal(err)
	}
	if len(b.asked) != 2 {
		t.Fatalf("asked for %q; an empty line must not be", b.asked)
	}
	orphan := early.paths[1]

	// The sync joined "Nie wiem" with the next line.
	paths, err := tts.SynthTo(ctx, b, []string{"Tak.", "Nie wiem, co dalej."}, dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer tts.Release(paths, true)
	if len(b.asked) != 3 || b.asked[2] != "Nie wiem, co dalej." {
		t.Fatalf("asked for %q; only the changed line is new", b.asked)
	}
	early.finish(true)
	early.finish(true) // only the first call counts
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the early-only clip stays: %v", err)
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("a clip the track needs is gone: %v", err)
		}
	}
}

// TestRemoveTracks: a decoded track a killed run left an hour ago is deleted,
// a `file` run's too, and nothing else: not a fresh track (a `file` run may be
// voicing it right now), nor other work files.
func TestRemoveTracks(t *testing.T) {
	cfg := config.Config{WorkDir: t.TempDir()}
	write := func(dir, name string, age time.Duration) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(f, at, at); err != nil {
			t.Fatal(err)
		}
		return f
	}
	track := write(workDir(cfg, "/m/a.mkv", false), trackFile, 2*time.Hour)
	other := write(workDir(cfg, "/m/a.mkv", false), "lektor.mka", 2*time.Hour)
	byHand := write(workDir(cfg, "/m/b.mkv", true), trackFile, 2*time.Hour)
	fresh := write(workDir(cfg, "/m/c.mkv", true), trackFile, time.Minute)
	RemoveTracks(cfg)
	for _, f := range []string{track, byHand} {
		if _, err := os.Stat(f); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("left track kept: %v", err)
		}
	}
	for _, f := range []string{other, fresh} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s removed: %v", f, err)
		}
	}
}

// wavBackend answers every line with the same short tone.
type wavBackend struct {
	fakeBackend
	wav []byte
}

func (b wavBackend) Synth(context.Context, string) ([]byte, error) { return b.wav, nil }

// embeddedVideo makes a 30 s video whose only Polish subtitle is embedded, with n lines.
func embeddedVideo(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	var srt strings.Builder
	for i := range n {
		fmt.Fprintf(&srt, "%d\n00:00:%02d,000 --> 00:00:%02d,500\nLinia numer %d.\n\n", i+1, 2+2*i, 3+2*i, i+1)
	}
	sub := filepath.Join(dir, "in.srt")
	if err := os.WriteFile(sub, []byte(srt.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(dir, "Film.mkv")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y", "-t", "30", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-i", sub, "-map", "0:a", "-map", "1:s", "-c:a", "flac", "-c:s", "srt",
		"-metadata:s:a:0", "language=eng", "-metadata:s:s:0", "language=pol", video)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make video: %v: %s", err, out)
	}
	return video
}

// TestProcessHealsUnreadableClips: cached clips ffmpeg cannot read (a power
// cut mid-write) are deleted once the video lets go of them, so the next
// attempt synthesizes them again. A `file` run leaves them: the daemon
// beside it may hold them.
func TestProcessHealsUnreadableClips(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	cfg := config.Config{WorkDir: filepath.Join(dir, "work"), TTSRate: 1, TTSConcurrency: 2,
		DuckGain: 0.3, Ramp: 0.15, VoiceLag: 0.35, MaxLag: 1.5, MaxTempo: 1.15, VoiceLevel: 0.12}
	video := embeddedVideo(t, 12)
	cached := func() int {
		t.Helper()
		entries, err := os.ReadDir(ClipsDir(cfg))
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	b := &countingBackend{} // answers with bytes that are not audio

	for _, opts := range []Options{{Out: filepath.Join(dir, "x.mka"), ByHand: true}, {Out: filepath.Join(dir, "x.mka")}} {
		_, err := Process(context.Background(), video, cfg, b, nil, opts)
		var te *TTSError
		if !errors.As(err, &te) || len(te.Clips) == 0 {
			t.Fatalf("ByHand %v: err = %v, want a TTSError naming the clips", opts.ByHand, err)
		}
		if n := cached(); opts.ByHand && n != len(te.Clips) {
			t.Errorf("a file run left %d of %d clips", n, len(te.Clips))
		} else if !opts.ByHand && n != 0 {
			t.Errorf("%d unreadable clips kept, want all deleted", n)
		}
	}
}

// TestProcessReadsEmbeddedSubtitleWithTheAudio: a whole file's embedded
// subtitle comes out of the audio decode, and is gated after it.
func TestProcessReadsEmbeddedSubtitleWithTheAudio(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	clip := filepath.Join(dir, "clip.wav")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i",
		"sine=frequency=300:sample_rate=24000:duration=0.5", clip).CombinedOutput(); err != nil {
		t.Fatalf("make clip: %v: %s", err, out)
	}
	wav, err := os.ReadFile(clip)
	if err != nil {
		t.Fatal(err)
	}
	backend := wavBackend{fakeBackend{appliesRate: true}, wav}
	cfg := config.Config{WorkDir: filepath.Join(dir, "work"), TTSRate: 1, TTSConcurrency: 2,
		DuckGain: 0.3, Ramp: 0.15, VoiceLag: 0.35, MaxLag: 1.5, MaxTempo: 1.15, VoiceLevel: 0.12}
	out := filepath.Join(dir, "out.mka")

	res, err := Process(context.Background(), embeddedVideo(t, 12), cfg, backend, nil, Options{Out: out})
	if err != nil {
		t.Fatal(err)
	}
	if res.Report.Subtitle != "embedded subtitle #0" || res.Report.Cues == 0 {
		t.Errorf("report %+v", res.Report)
	}
	if _, err := os.Stat(out); err != nil {
		t.Errorf("no track written: %v", err)
	}

	// Too few lines: rejected after the decode, as it was after the extraction.
	_, err = Process(context.Background(), embeddedVideo(t, 3), cfg, backend, nil, Options{Out: out})
	var reject *RejectError
	if !errors.As(err, &reject) || !strings.Contains(reject.Reason, "too few cues") {
		t.Errorf("err = %v, want a reject for too few cues", err)
	}

	// A scene still extracts it first: the window needs the cues' times.
	scene := filepath.Join(dir, "scene.mka")
	if _, err := Process(context.Background(), embeddedVideo(t, 12), cfg, backend, nil, Options{Start: 4, Length: 10, Out: scene}); err != nil {
		t.Fatal(err)
	}
}

func TestSidecarPathPerLanguage(t *testing.T) {
	if got := SidecarPath("/m/Film.mkv", lang.Get("ru")); got != "/m/Film.ru.lektor.mka" {
		t.Errorf("ru sidecar %q", got)
	}
}

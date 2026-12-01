package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mac-lucky/ai-lektor/internal/arr"
	"github.com/mac-lucky/ai-lektor/internal/config"
	"github.com/mac-lucky/ai-lektor/internal/lang"
	"github.com/mac-lucky/ai-lektor/internal/normalize"
	"github.com/mac-lucky/ai-lektor/internal/pipeline"
	"github.com/mac-lucky/ai-lektor/internal/tts"
)

var pl = lang.Get("pl")

func TestMain(m *testing.M) {
	// Test files are created moments before each run.
	QuietPeriod = 0
	os.Exit(m.Run())
}

func touch(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func names(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = filepath.Base(p)
	}
	return out
}

func TestVideosSkipPartialAndHidden(t *testing.T) {
	dir := t.TempDir()
	touch(t, filepath.Join(dir, "a.mp4"))
	touch(t, filepath.Join(dir, "a.lektor-part.mp4"))
	touch(t, filepath.Join(dir, "._a.mp4"))
	touch(t, filepath.Join(dir, "a.pl.srt"))
	touch(t, filepath.Join(dir, "a.pl.lektor.mka"))
	touch(t, filepath.Join(dir, ".hidden", "b.mp4"))
	touch(t, filepath.Join(dir, "@eaDir", "c.mkv"))
	touch(t, filepath.Join(dir, "Season 1", "d.MKV"))
	touch(t, filepath.Join(dir, "e.ts")) // `file` voices it, a run does not
	got := names(Videos([]string{dir, filepath.Join(dir, "missing")}))
	if !slices.Equal(got, []string{"a.mp4", "d.MKV"}) {
		t.Errorf("Videos = %v", got)
	}
}

func TestOrphanedLektorTrackIsFound(t *testing.T) {
	dir := t.TempDir()
	touch(t, filepath.Join(dir, "Old WEBDL-720p.pl.lektor.mka"))
	touch(t, filepath.Join(dir, "Kept.mp4"))
	touch(t, filepath.Join(dir, "Kept.pl.lektor.mka"))
	touch(t, filepath.Join(dir, "Upper.MKV"))
	touch(t, filepath.Join(dir, "Upper.pl.lektor.mka"))
	touch(t, filepath.Join(dir, "sub", "Gone.pl.lektor.mka"))
	// Voiced by `ai-lektor file`: the video is there, only not one a run voices.
	touch(t, filepath.Join(dir, "Recording.TS"))
	touch(t, filepath.Join(dir, "Recording.pl.lektor.mka"))
	// A leftover extra does not keep a track whose video is gone.
	touch(t, filepath.Join(dir, "Old WEBDL-720p.nfo"))
	got := names(Orphans([]string{dir}, pl))
	if !slices.Equal(got, []string{"Old WEBDL-720p.pl.lektor.mka", "Gone.pl.lektor.mka"}) {
		t.Errorf("Orphans = %v", got)
	}
}

func TestFingerprintFollowsVideoAndSubtitle(t *testing.T) {
	dir := t.TempDir()
	video := touch(t, filepath.Join(dir, "Film.mkv"))
	side := ""
	orig := sidecarSubtitle
	sidecarSubtitle = func(string, lang.Language) string { return side }
	t.Cleanup(func() { sidecarSubtitle = orig })

	plain, err := Fingerprint(video, pl)
	if err != nil || strings.Contains(plain, "|") {
		t.Fatalf("Fingerprint = %q, %v", plain, err)
	}
	side = touch(t, filepath.Join(dir, "Film.pl.srt"))
	withSub, _ := Fingerprint(video, pl)
	if withSub == plain || !strings.Contains(withSub, "|Film.pl.srt:") {
		t.Errorf("a new subtitle does not change the key: %q", withSub)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(side, later, later); err != nil {
		t.Fatal(err)
	}
	if touched, _ := Fingerprint(video, pl); touched == withSub {
		t.Error("a changed subtitle does not change the key")
	}
	if _, err := Fingerprint(filepath.Join(dir, "missing.mkv"), pl); err == nil {
		t.Error("a missing video has a fingerprint")
	}
}

// A directory's listing is shared among its videos for a while, then read
// again, so a subtitle added mid-run still reaches the fingerprint.
func TestDirCacheSharesThenRereads(t *testing.T) {
	dir := t.TempDir()
	video := touch(t, filepath.Join(dir, "Film.mkv"))
	c := dirCache{maxAge: time.Hour}
	if n := len(c.read(dir)); n != 1 {
		t.Fatalf("listed %d entries", n)
	}
	touch(t, filepath.Join(dir, "Film.pl.srt"))
	if n := len(c.read(dir)); n != 1 {
		t.Error("the listing was read again within maxAge")
	}
	c.maxAge = 0
	if n := len(c.read(dir)); n != 2 {
		t.Error("an old listing was kept past maxAge")
	}
	// The real lookup behind Fingerprint goes through the shared cache.
	listings.reset()
	t.Cleanup(listings.reset)
	if key, err := Fingerprint(video, pl); err != nil || !strings.Contains(key, "|Film.pl.srt:") {
		t.Errorf("Fingerprint = %q, %v", key, err)
	}
}

func TestStateBacksOffAndResetsOnChange(t *testing.T) {
	s := LoadState(t.TempDir())
	now := time.Date(2026, 11, 1, 1, 0, 0, 0, time.Local)
	s.Record("/v.mp4", "k1", StatusRejected, now, "out of sync", nil)
	if s.Due("/v.mp4", "k1", now.Add(23*time.Hour)) {
		t.Error("due before the first day passed")
	}
	if !s.Due("/v.mp4", "k1", now.Add(24*time.Hour+time.Minute)) {
		t.Error("not due after a day")
	}
	s.Record("/v.mp4", "k1", StatusRejected, now, "out of sync", nil)
	if s.Items["/v.mp4"].Attempts != 2 || s.Due("/v.mp4", "k1", now.AddDate(0, 0, 2)) {
		t.Errorf("second attempt: %+v", s.Items["/v.mp4"])
	}
	s.Record("/v.mp4", "k1", StatusFailed, now, "boom", nil)
	s.Record("/v.mp4", "k1", StatusFailed, now, "boom", nil)
	s.Record("/v.mp4", "k1", StatusFailed, now, "boom", nil)
	if e := s.Items["/v.mp4"]; e.Attempts != 5 || e.RetryAfter != now.AddDate(0, 0, 30).Format(timeLayout) {
		t.Errorf("back-off does not stop at 30 days: %+v", e)
	}
	// A new subtitle or an upgraded video makes it due at once, and starts the count again.
	if !s.Due("/v.mp4", "k2", now) {
		t.Error("changed fingerprint not due")
	}
	s.Record("/v.mp4", "k2", StatusRejected, now, "", nil)
	if s.Items["/v.mp4"].Attempts != 1 {
		t.Errorf("attempts not reset: %+v", s.Items["/v.mp4"])
	}
}

func TestStateDoneIsFinalUntilTheVideoChanges(t *testing.T) {
	dir := t.TempDir()
	s := LoadState(dir)
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.Local)
	s.Record("/v.mp4", "k1", StatusDone, now, "", &pipeline.Report{Cues: 3})
	s.Record("/w.mp4", "k1", StatusSkipped, now, "already has Polish audio", nil)
	s.Save()
	again := LoadState(dir)
	if again.Due("/v.mp4", "k1", now.AddDate(0, 0, 400)) || again.Due("/w.mp4", "k1", now.AddDate(1, 0, 0)) {
		t.Error("done or skipped video is due again")
	}
	if !again.Due("/v.mp4", "k2", now) {
		t.Error("changed video not due")
	}
	if again.Items["/w.mp4"].Reason != "already has Polish audio" {
		t.Errorf("reason lost: %+v", again.Items["/w.mp4"])
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json.tmp")); !os.IsNotExist(err) {
		t.Error("temporary state file left behind")
	}
}

func TestBrokenStateStartsEmpty(t *testing.T) {
	dir := t.TempDir()
	touch(t, filepath.Join(dir, "state.json"))
	if s := LoadState(dir); len(s.Items) != 0 || !s.Due("/v.mp4", "k", time.Now()) || !s.recovering {
		t.Error("broken state not replaced")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "state.json.broken")); err != nil || string(data) != "x" {
		t.Errorf("broken state not kept aside: %q, %v", data, err)
	}
}

// After a broken state file, a lektor track newer than its video stands in
// for the lost entry until a full run has rebuilt the state; a state file
// that is simply missing voices everything, as before.
func TestLostStateKeepsVoicedTracks(t *testing.T) {
	var voiced []string
	cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
		voiced = append(voiced, filepath.Base(video))
		return &pipeline.Result{Output: touch(t, pipeline.SidecarPath(video, pl))}, nil
	})
	backend := &fakeBackend{}
	backend.up.Store(true)
	past := time.Now().Add(-2 * time.Hour)
	for _, n := range []string{"done.mkv", "upgraded.mkv", "new.mkv"} {
		v := touch(t, filepath.Join(lib, n))
		if err := os.Chtimes(v, past, past); err != nil {
			t.Fatal(err)
		}
	}
	touch(t, filepath.Join(lib, "done.pl.lektor.mka"))
	old := touch(t, filepath.Join(lib, "upgraded.pl.lektor.mka"))
	if err := os.Chtimes(old, past.Add(-time.Hour), past.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	touch(t, filepath.Join(cfg.StateDir, "state.json"))

	RunOnce(context.Background(), cfg, backend, nil)
	if !slices.Equal(voiced, []string{"new.mkv", "upgraded.mkv"}) {
		t.Errorf("voiced %v, want only the videos with no current track", voiced)
	}
	s := LoadState(cfg.StateDir)
	if e := s.Items[filepath.Join(lib, "done.mkv")]; e.Status != StatusDone {
		t.Errorf("done.mkv: %+v, want done", e)
	}
	if s.recovering || exists(filepath.Join(cfg.StateDir, "state.json.broken")) {
		t.Error("a full run did not end the recovery")
	}

	// Deleted on purpose: no .broken, so every video is voiced again.
	if err := os.Remove(filepath.Join(cfg.StateDir, "state.json")); err != nil {
		t.Fatal(err)
	}
	voiced = nil
	RunOnce(context.Background(), cfg, backend, nil)
	if len(voiced) != 3 {
		t.Errorf("voiced %v after the state was deleted, want all three", voiced)
	}
}

// The recovery ends only after a run that read every library directory,
// found every root non-empty, was not stopped and saved the state: anything
// less may have missed videos whose entries were lost, and those would be
// voiced again once the recovery is over.
func TestLostStateRecoveryNeedsAWholeRun(t *testing.T) {
	cases := map[string]func(t *testing.T, cfg *config.Config, lib string, fail *atomic.Bool){
		"empty root": func(t *testing.T, cfg *config.Config, _ string, _ *atomic.Bool) {
			empty := filepath.Join(t.TempDir(), "tv")
			if err := os.MkdirAll(empty, 0o750); err != nil {
				t.Fatal(err)
			}
			cfg.LibraryDirs = append(cfg.LibraryDirs, empty)
		},
		"unreadable root": func(_ *testing.T, cfg *config.Config, _ string, _ *atomic.Bool) {
			cfg.LibraryDirs = append(cfg.LibraryDirs, filepath.Join(filepath.Dir(cfg.StateDir), "not-mounted"))
		},
		"unreadable subdirectory": func(t *testing.T, _ *config.Config, lib string, _ *atomic.Bool) {
			if os.Geteuid() == 0 {
				t.Skip("root reads any directory")
			}
			season := filepath.Join(lib, "Show", "Season 1")
			touch(t, filepath.Join(season, "e1.mkv"))
			if err := os.Chmod(season, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(season, 0o750) })
		},
		"stopped by TTS failures": func(_ *testing.T, _ *config.Config, _ string, fail *atomic.Bool) {
			fail.Store(true)
		},
		"state not saved": func(t *testing.T, cfg *config.Config, _ string, _ *atomic.Bool) {
			// A directory where the temporary state file goes fails the save, even for root.
			if err := os.MkdirAll(filepath.Join(cfg.StateDir, "state.json.tmp"), 0o750); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			var fail atomic.Bool
			cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
				if fail.Load() {
					return nil, &pipeline.TTSError{Err: errors.New("HTTP 500")}
				}
				return &pipeline.Result{Output: touch(t, pipeline.SidecarPath(video, pl))}, nil
			})
			backend := &fakeBackend{}
			backend.up.Store(true)
			for _, n := range []string{"a.mkv", "b.mkv", "c.mkv"} {
				touch(t, filepath.Join(lib, n))
			}
			broken := touch(t, filepath.Join(cfg.StateDir, "state.json.broken"))
			setup(t, &cfg, lib, &fail)
			RunOnce(context.Background(), cfg, backend, nil)
			if !exists(broken) {
				t.Error("the recovery ended after a run that did not see the whole library")
			}
		})
	}
}

// While recovering, a lektor track older than the video's sidecar subtitle
// was voiced from an older subtitle and is voiced again; with OUTPUT_MODE=remux
// a track beside the video is not what a run writes, so none is adopted.
func TestLostStateAdoptsOnlyCurrentSidecars(t *testing.T) {
	var voiced []string
	cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
		voiced = append(voiced, filepath.Base(video))
		return &pipeline.Result{Output: video}, nil
	})
	backend := &fakeBackend{}
	backend.up.Store(true)
	video := func(name string, track, subtitle time.Duration) string {
		t.Helper()
		past := time.Now().Add(-3 * time.Hour)
		v := touch(t, filepath.Join(lib, name+".mkv"))
		for path, at := range map[string]time.Time{
			v:                                  past,
			pipeline.SidecarPath(v, pl):        past.Add(track),
			filepath.Join(lib, name+".pl.srt"): past.Add(subtitle),
		} {
			touch(t, path)
			if err := os.Chtimes(path, at, at); err != nil {
				t.Fatal(err)
			}
		}
		return v
	}
	video("current", 2*time.Hour, time.Hour)
	video("newsub", time.Hour, 2*time.Hour)
	sidecarSubtitle = func(v string, _ lang.Language) string { return strings.TrimSuffix(v, ".mkv") + ".pl.srt" }
	broken := touch(t, filepath.Join(cfg.StateDir, "state.json.broken"))

	RunOnce(context.Background(), cfg, backend, nil)
	if !slices.Equal(voiced, []string{"newsub.mkv"}) {
		t.Errorf("voiced %v, want only the video whose subtitle is newer than its track", voiced)
	}

	// Remux: everything without an entry is voiced, the recovery or not.
	if err := os.Remove(filepath.Join(cfg.StateDir, "state.json")); err != nil {
		t.Fatal(err)
	}
	touch(t, broken)
	cfg.OutputMode = "remux"
	voiced = nil
	RunOnce(context.Background(), cfg, backend, nil)
	if len(voiced) != 2 {
		t.Errorf("voiced %v with OUTPUT_MODE=remux, want both", voiced)
	}
}

type fakeBackend struct{ up atomic.Bool }

func (*fakeBackend) Name() string                                  { return "fake" }
func (*fakeBackend) Ext() string                                   { return "wav" }
func (*fakeBackend) AppliesRate() bool                             { return true }
func (b *fakeBackend) Available(context.Context) bool              { return b.up.Load() }
func (*fakeBackend) Synth(context.Context, string) ([]byte, error) { return nil, nil }
func (*fakeBackend) Identity() string                              { return "fake" }

var _ tts.Backend = (*fakeBackend)(nil)

// library sets up a library and state dir and swaps the pipeline for fn.
func library(t *testing.T, fn func(video string) (*pipeline.Result, error)) (config.Config, string) {
	t.Helper()
	root := t.TempDir()
	cfg := config.Config{LibraryDirs: []string{filepath.Join(root, "lib")}, StateDir: filepath.Join(root, "state"), WorkDir: filepath.Join(root, "work")}
	process = func(_ context.Context, video string, _ config.Config, _ tts.Backend, _ *normalize.LLM, _ pipeline.Options) (*pipeline.Result, error) {
		return fn(video)
	}
	orig := sidecarSubtitle
	sidecarSubtitle = func(string, lang.Language) string { return "" }
	t.Cleanup(func() { process, sidecarSubtitle = pipeline.Process, orig })
	return cfg, filepath.Join(root, "lib")
}

func TestRunOnceRecordsEveryOutcome(t *testing.T) {
	cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
		switch filepath.Base(video) {
		case "a.mkv":
			return &pipeline.Result{Output: video, Report: pipeline.Report{Cues: 10}}, nil
		case "b.mkv":
			return nil, &pipeline.SkipError{Reason: "already has Polish audio"}
		case "c.mkv":
			return nil, &pipeline.RejectError{Reason: "out of sync"}
		case "d.mkv":
			panic("index out of range")
		}
		return nil, errors.New("ffmpeg exited 1")
	})
	for _, n := range []string{"a.mkv", "b.mkv", "c.mkv", "d.mkv", "e.mkv"} {
		touch(t, filepath.Join(lib, n))
	}
	orphan := touch(t, filepath.Join(lib, "gone.pl.lektor.mka"))
	backend := &fakeBackend{}
	backend.up.Store(true)

	RunOnce(context.Background(), cfg, backend, nil)

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Error("orphaned lektor track kept")
	}
	s := LoadState(cfg.StateDir)
	want := map[string]string{"a.mkv": StatusDone, "b.mkv": StatusSkipped, "c.mkv": StatusRejected, "d.mkv": StatusFailed, "e.mkv": StatusFailed}
	for n, status := range want {
		if got := s.Items[filepath.Join(lib, n)]; got.Status != status {
			t.Errorf("%s: %+v, want %s", n, got, status)
		}
	}
	if r := s.Items[filepath.Join(lib, "d.mkv")].Reason; !strings.Contains(r, "panic") {
		t.Errorf("panic not recorded: %q", r)
	}
	if r := s.Items[filepath.Join(lib, "a.mkv")].Report; r == nil || r.Cues != 10 {
		t.Errorf("report lost: %+v", s.Items[filepath.Join(lib, "a.mkv")])
	}
}

func TestRunOnceDoesNothingWithoutBackend(t *testing.T) {
	calls := 0
	cfg, lib := library(t, func(string) (*pipeline.Result, error) { calls++; return &pipeline.Result{}, nil })
	touch(t, filepath.Join(lib, "a.mkv"))
	orphan := touch(t, filepath.Join(lib, "gone.pl.lektor.mka"))
	RunOnce(context.Background(), cfg, &fakeBackend{}, nil)
	if calls != 0 {
		t.Errorf("processed %d videos with no backend", calls)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Error("orphan removed although the run did nothing")
	}
}

func TestRunOnceStopsWhenBackendGoesAway(t *testing.T) {
	backend := &fakeBackend{}
	backend.up.Store(true)
	var seen []string
	cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
		seen = append(seen, filepath.Base(video))
		backend.up.Store(false)
		return nil, &pipeline.TTSError{Err: errors.New("connection refused")}
	})
	touch(t, filepath.Join(lib, "a.mkv"))
	touch(t, filepath.Join(lib, "b.mkv"))
	RunOnce(context.Background(), cfg, backend, nil)
	if !slices.Equal(seen, []string{"a.mkv"}) {
		t.Errorf("processed %v after the backend went away", seen)
	}
	// A broken backend is not the video's fault: no attempt is charged, only
	// the video's own count of failed syntheses.
	if got := LoadState(cfg.StateDir).Items[filepath.Join(lib, "a.mkv")]; got.Status != "" || got.Attempts != 0 || got.TTSFailures != 1 {
		t.Errorf("TTS failure recorded against the video: %+v", got)
	}
}

// Skips and rejects never ask the engine, so they do not hide that it fails.
func TestRunOnceTTSFailuresCountAcrossSkips(t *testing.T) {
	backend := &fakeBackend{}
	backend.up.Store(true)
	var seen []string
	cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
		seen = append(seen, filepath.Base(video))
		switch filepath.Base(video) {
		case "b.mkv":
			return nil, &pipeline.SkipError{Reason: "no Polish subtitle"}
		case "d.mkv":
			return nil, &pipeline.RejectError{Reason: "out of sync"}
		}
		return nil, &pipeline.TTSError{Err: errors.New("no audio received")}
	})
	for _, n := range []string{"a.mkv", "b.mkv", "c.mkv", "d.mkv", "e.mkv", "f.mkv"} {
		touch(t, filepath.Join(lib, n))
	}
	RunOnce(context.Background(), cfg, backend, nil)
	if !slices.Equal(seen, []string{"a.mkv", "b.mkv", "c.mkv", "d.mkv", "e.mkv"}) {
		t.Errorf("processed %v, want the run to stop at the third TTS failure", seen)
	}
}

// A video the engine refuses every time backs off after maxTTSFailures of
// its own, counted over runs.
func TestRunOnceVideoTTSFailuresBackOff(t *testing.T) {
	backend := &fakeBackend{}
	backend.up.Store(true)
	calls := 0
	cfg, lib := library(t, func(string) (*pipeline.Result, error) {
		calls++
		return nil, &pipeline.TTSError{Err: errors.New("HTTP 500")}
	})
	video := touch(t, filepath.Join(lib, "a.mkv"))
	for run := 1; run < maxTTSFailures; run++ {
		RunOnce(context.Background(), cfg, backend, nil)
		if e := LoadState(cfg.StateDir).Items[video]; e.TTSFailures != run || e.Status != "" || e.Attempts != 0 {
			t.Fatalf("after run %d: %+v", run, e)
		}
	}
	RunOnce(context.Background(), cfg, backend, nil)
	e := LoadState(cfg.StateDir).Items[video]
	if e.Status != StatusFailed || e.Attempts != 1 || e.RetryAfter == "" || e.TTSFailures != 0 {
		t.Fatalf("after %d failures: %+v, want a failed attempt with a back-off", maxTTSFailures, e)
	}
	RunOnce(context.Background(), cfg, backend, nil)
	if calls != maxTTSFailures {
		t.Errorf("processed %d times, want the back-off to hold it", calls)
	}
}

func TestRunOnceStopsAfterRepeatedTTSFailures(t *testing.T) {
	backend := &fakeBackend{}
	backend.up.Store(true) // says it is up, yet every synthesis fails
	var seen []string
	cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
		seen = append(seen, filepath.Base(video))
		return nil, &pipeline.TTSError{Err: errors.New("401 key expired")}
	})
	for _, n := range []string{"a.mkv", "b.mkv", "c.mkv", "d.mkv", "e.mkv"} {
		touch(t, filepath.Join(lib, n))
	}
	RunOnce(context.Background(), cfg, backend, nil)
	if len(seen) != maxTTSFailures {
		t.Errorf("processed %v, want the run to stop after %d failures", seen, maxTTSFailures)
	}
}

func TestRunOnceWaitsForRecentFiles(t *testing.T) {
	QuietPeriod = time.Hour
	defer func() { QuietPeriod = 0 }()
	calls := 0
	cfg, lib := library(t, func(string) (*pipeline.Result, error) { calls++; return &pipeline.Result{}, nil })
	touch(t, filepath.Join(lib, "fresh.mkv"))
	backend := &fakeBackend{}
	backend.up.Store(true)
	RunOnce(context.Background(), cfg, backend, nil)
	if calls != 0 {
		t.Errorf("voiced a file modified moments ago")
	}
}

func TestRunOnceDropsStaleSidecarAndRedoesMissingOne(t *testing.T) {
	backend := &fakeBackend{}
	backend.up.Store(true)
	cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
		if filepath.Base(video) == "upgraded.mkv" {
			return nil, &pipeline.RejectError{Reason: "out of sync"}
		}
		touch(t, pipeline.SidecarPath(video, pl))
		return &pipeline.Result{}, nil
	})
	upgraded := touch(t, filepath.Join(lib, "upgraded.mkv"))
	oldTrack := touch(t, pipeline.SidecarPath(upgraded, pl))
	deleted := touch(t, filepath.Join(lib, "deleted.mkv"))
	s := LoadState(cfg.StateDir)
	now := time.Now()
	s.Record(upgraded, "previous release", StatusDone, now, "", nil)
	key, _ := Fingerprint(deleted, pl)
	s.Record(deleted, key, StatusDone, now, "", nil) // its track was removed by hand
	s.Save()

	RunOnce(context.Background(), cfg, backend, nil)

	if exists(oldTrack) {
		t.Error("the previous release's lektor track survived a rejected upgrade")
	}
	if !exists(pipeline.SidecarPath(deleted, pl)) {
		t.Error("a done video whose track went missing was not voiced again")
	}
}

func TestRunOnceStopsOnCancelWithoutRecording(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg, lib := library(t, func(string) (*pipeline.Result, error) {
		cancel()
		return nil, context.Canceled
	})
	touch(t, filepath.Join(lib, "a.mkv"))
	touch(t, filepath.Join(lib, "b.mkv"))
	backend := &fakeBackend{}
	backend.up.Store(true)
	RunOnce(ctx, cfg, backend, nil)
	if n := len(LoadState(cfg.StateDir).Items); n != 0 {
		t.Errorf("an interrupted video was recorded (%d entries)", n)
	}
}

func TestRunOnceSkipsWhatIsNotDue(t *testing.T) {
	calls := 0
	cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
		calls++
		touch(t, pipeline.SidecarPath(video, pl))
		return &pipeline.Result{}, nil
	})
	touch(t, filepath.Join(lib, "a.mkv"))
	backend := &fakeBackend{}
	backend.up.Store(true)
	RunOnce(context.Background(), cfg, backend, nil)
	RunOnce(context.Background(), cfg, backend, nil)
	if calls != 1 {
		t.Errorf("a done video was processed %d times", calls)
	}
}

// A video gone from a directory that still lists something is forgotten;
// one in an empty or missing directory (a share not mounted yet) is kept.
func TestRunOnceForgetsVideosThatAreGone(t *testing.T) {
	cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
		return &pipeline.Result{Output: touch(t, pipeline.SidecarPath(video, pl))}, nil
	})
	backend := &fakeBackend{}
	backend.up.Store(true)
	kept := touch(t, filepath.Join(lib, "Film", "Film 2160p.mkv"))
	if err := os.MkdirAll(filepath.Join(lib, "Unmounted"), 0o750); err != nil {
		t.Fatal(err)
	}
	s := LoadState(cfg.StateDir)
	now := time.Now()
	gone := filepath.Join(lib, "Film", "Film 1080p.mkv")
	unmounted := filepath.Join(lib, "Unmounted", "Show.mkv")
	elsewhere := filepath.Join(lib, "Missing", "Show.mkv")
	for _, v := range []string{gone, unmounted, elsewhere} {
		s.Record(v, "k", StatusDone, now, "", nil)
	}
	s.Save()

	RunOnce(context.Background(), cfg, backend, nil)
	items := LoadState(cfg.StateDir).Items
	if _, ok := items[gone]; ok {
		t.Error("the entry of a video gone from its directory was kept")
	}
	for _, v := range []string{kept, unmounted, elsewhere} {
		if _, ok := items[v]; !ok {
			t.Errorf("%s was forgotten", v)
		}
	}
}

func TestPruneClips(t *testing.T) {
	dir := t.TempDir()
	old := touch(t, filepath.Join(dir, "old.wav"))
	fresh := touch(t, filepath.Join(dir, "fresh.wav"))
	past := time.Now().Add(-ClipMaxAge - time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	pruneClips(dir, time.Now().Add(-ClipMaxAge))
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("old clip kept")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("fresh clip removed")
	}
}

func TestDaemon(t *testing.T) {
	calls := 0
	cfg, lib := library(t, func(string) (*pipeline.Result, error) { calls++; return &pipeline.Result{}, nil })
	touch(t, filepath.Join(lib, "a.mkv"))
	backend := &fakeBackend{}
	backend.up.Store(true)

	cfg.RunNow = true
	if err := Daemon(context.Background(), cfg, backend, nil); err != nil || calls != 1 {
		t.Errorf("RUN_NOW: err %v, %d runs", err, calls)
	}

	// Scheduled: waits for the next slot and returns when stopped.
	cfg.RunNow = false
	cfg.CronSchedule = config.DefaultCron
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := Daemon(ctx, cfg, backend, nil); err != nil || calls != 1 {
		t.Errorf("scheduled: err %v, %d runs", err, calls)
	}
	cfg.CronSchedule = "nonsense"
	if err := Daemon(context.Background(), cfg, backend, nil); err == nil {
		t.Error("a bad schedule did not fail")
	}
}

func TestOrphansIncludeStaleTempFiles(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * time.Hour)
	for _, name := range []string{"Film.mp4", "Film.lektor-part.mp4", "Film.pl.lektor.lektor-part.mka", "Fresh.mp4", "Fresh.lektor-part.mp4"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"Film.lektor-part.mp4", "Film.pl.lektor.lektor-part.mka"} {
		if err := os.Chtimes(filepath.Join(dir, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, p := range Orphans([]string{dir}, pl) {
		got = append(got, filepath.Base(p))
	}
	slices.Sort(got)
	want := []string{"Film.lektor-part.mp4", "Film.pl.lektor.lektor-part.mka"}
	if !slices.Equal(got, want) {
		t.Fatalf("Orphans = %v, want %v", got, want)
	}
}

func TestRunOnceVoicesVideosSideBySide(t *testing.T) {
	var running, peak atomic.Int32
	both := make(chan struct{})
	var once sync.Once
	cfg, lib := library(t, func(string) (*pipeline.Result, error) {
		n := running.Add(1)
		defer running.Add(-1)
		if n == 2 {
			once.Do(func() { close(both) })
		}
		peak.Store(max(peak.Load(), n))
		// Hold until the other video is under way too, or give up.
		select {
		case <-both:
		case <-time.After(2 * time.Second):
		}
		return &pipeline.Result{}, nil
	})
	cfg.VideoConcurrency = 2
	for _, n := range []string{"a.mkv", "b.mkv", "c.mkv"} {
		touch(t, filepath.Join(lib, n))
	}
	backend := &fakeBackend{}
	backend.up.Store(true)
	RunOnce(context.Background(), cfg, backend, nil)
	if peak.Load() != 2 {
		t.Errorf("at most %d videos at once, want 2", peak.Load())
	}
	s := LoadState(cfg.StateDir)
	for _, n := range []string{"a.mkv", "b.mkv", "c.mkv"} {
		if s.Items[filepath.Join(lib, n)].Status != StatusDone {
			t.Errorf("%s: %+v", n, s.Items[filepath.Join(lib, n)])
		}
	}
}

// A failing backend stops new videos but lets the one beside it finish, as
// the sequential runner never interrupted a healthy video.
func TestRunOnceTTSStopLetsTheOtherVideoFinish(t *testing.T) {
	backend := &fakeBackend{}
	backend.up.Store(true)
	bStarted, aDone := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var seen []string
	cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
		mu.Lock()
		seen = append(seen, filepath.Base(video))
		mu.Unlock()
		switch filepath.Base(video) {
		case "a.mkv":
			defer close(aDone)
			<-bStarted
			backend.up.Store(false)
			return nil, &pipeline.TTSError{Err: errors.New("connection refused")}
		case "b.mkv":
			close(bStarted)
			<-aDone
			time.Sleep(100 * time.Millisecond) // a's failure is recorded meanwhile
			return &pipeline.Result{}, nil
		}
		return &pipeline.Result{}, nil
	})
	cfg.VideoConcurrency = 2
	for _, n := range []string{"a.mkv", "b.mkv", "c.mkv"} {
		touch(t, filepath.Join(lib, n))
	}
	RunOnce(context.Background(), cfg, backend, nil)
	s := LoadState(cfg.StateDir)
	if got := s.Items[filepath.Join(lib, "b.mkv")].Status; got != StatusDone {
		t.Errorf("the video beside the failure ended %q, want done", got)
	}
	if slices.Contains(seen, "c.mkv") {
		t.Errorf("a new video started after the backend failed: %v", seen)
	}
}

// TestRerunWaitsForSync: only a video rejected or failed with the same inputs
// skips the synthesis before its sync; a new release or subtitle does not.
func TestRerunWaitsForSync(t *testing.T) {
	for _, c := range []struct {
		it   item
		want bool
	}{
		{item{key: "k1"}, false},
		{item{key: "k1", seen: true, prev: Entry{Key: "k1", Status: StatusRejected}}, true},
		{item{key: "k1", seen: true, prev: Entry{Key: "k1", Status: StatusFailed}}, true},
		{item{key: "k2", seen: true, prev: Entry{Key: "k1", Status: StatusRejected}}, false},
		{item{key: "k1", seen: true, prev: Entry{Key: "k1", Status: StatusDone}}, false},
	} {
		if got := c.it.rerun(); got != c.want {
			t.Errorf("rerun(%+v) = %v, want %v", c.it, got, c.want)
		}
	}
}

// TestPolishProductionIsSkipped: a title Radarr or Sonarr list as Polish is
// never voiced, a lektor track it got before is deleted, and a failed lookup
// voices nothing rather than guessing.
func TestPolishProductionIsSkipped(t *testing.T) {
	var voiced []string
	cfg, lib := library(t, func(video string) (*pipeline.Result, error) {
		voiced = append(voiced, filepath.Base(video))
		return &pipeline.Result{Output: touch(t, pipeline.SidecarPath(video, pl))}, nil
	})
	cfg.RadarrURL = "http://radarr.invalid" // the lookup is stubbed; this marks it configured
	polish := touch(t, filepath.Join(lib, "Polski Film (2022)", "Polski Film (2022).mp4"))
	track := touch(t, filepath.Join(lib, "Polski Film (2022)", "Polski Film (2022).pl.lektor.mka"))
	touch(t, filepath.Join(lib, "English Film (2013)", "English Film (2013).mp4"))
	backend := &fakeBackend{}
	backend.up.Store(true)

	originalFolders = func(context.Context, []arr.App, string) (map[string]bool, error) {
		return nil, errors.New("radarr: HTTP 401")
	}
	t.Cleanup(func() { originalFolders = arr.Folders })
	RunOnce(context.Background(), cfg, backend, nil)
	if len(voiced) != 0 {
		t.Fatalf("voiced %v although the lookup failed", voiced)
	}

	originalFolders = func(context.Context, []arr.App, string) (map[string]bool, error) {
		return map[string]bool{"Polski Film (2022)": true}, nil
	}
	RunOnce(context.Background(), cfg, backend, nil)
	if len(voiced) != 1 || voiced[0] != "English Film (2013).mp4" {
		t.Errorf("voiced %v, want only English Film", voiced)
	}
	if _, err := os.Stat(track); !os.IsNotExist(err) {
		t.Error("the Polish production's lektor track was kept")
	}
	if e := LoadState(cfg.StateDir).Items[polish]; e.Status != StatusSkipped || e.Reason != reasonNative(pl) {
		t.Errorf("state %+v, want skipped as a Polish production", e)
	}

	// Asked again with the same verdict: nothing is voiced or recorded anew.
	at := LoadState(cfg.StateDir).Items[polish].At
	RunOnce(context.Background(), cfg, backend, nil)
	if len(voiced) != 1 || LoadState(cfg.StateDir).Items[polish].At != at {
		t.Errorf("a second run voiced %v or recorded the skip again", voiced)
	}

	// No longer listed as Polish: the skip does not outlive the verdict.
	originalFolders = func(context.Context, []arr.App, string) (map[string]bool, error) { return map[string]bool{}, nil }
	RunOnce(context.Background(), cfg, backend, nil)
	if len(voiced) != 2 || voiced[1] != "Polski Film (2022).mp4" {
		t.Errorf("voiced %v; a title no longer Polish must be voiced", voiced)
	}
}

// TestReasonNativeKeepsTheStateString: state.json written before LANGUAGE
// existed holds this exact reason; it must still match.
func TestReasonNativeKeepsTheStateString(t *testing.T) {
	if got := reasonNative(pl); got != "polish production (radarr/sonarr)" {
		t.Errorf("reasonNative(pl) = %q", got)
	}
	if got := reasonNative(lang.Get("ru")); got != "russian production (radarr/sonarr)" {
		t.Errorf("reasonNative(ru) = %q", got)
	}
}

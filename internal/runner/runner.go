// Package runner walks the library, remembers what happened, and runs on a schedule.
//
// State is one JSON file keyed by video path. An entry is current while the
// video and its subtitle are unchanged (size and mtime), so a Sonarr/Radarr
// upgrade or a new subtitle from Bazarr makes the video due again. Rejections
// and failures back off: 1, 3, 7, then 30 days.
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/mac-lucky/ai-lector/internal/arr"
	"github.com/mac-lucky/ai-lector/internal/config"
	"github.com/mac-lucky/ai-lector/internal/lang"
	"github.com/mac-lucky/ai-lector/internal/media"
	"github.com/mac-lucky/ai-lector/internal/normalize"
	"github.com/mac-lucky/ai-lector/internal/pipeline"
	"github.com/mac-lucky/ai-lector/internal/tts"
)

// VideoExt are the extensions, lower case, of the files a run voices.
var VideoExt = []string{".mkv", ".mp4", ".m4v", ".avi"}

// fileOnlyExt are containers `ai-lector file` can voice but a run does not:
// the lektor track next to one is not an orphan.
var fileOnlyExt = []string{".ts", ".m2ts", ".mts", ".webm", ".mov", ".mpg", ".mpeg", ".wmv", ".vob", ".flv", ".ogv", ".3gp"}

// DeferDays is the wait after the 1st, 2nd, 3rd and later rejection or failure.
var DeferDays = []int{1, 3, 7, 30}

// ClipMaxAge is how long an unused clip stays in the shared cache.
const ClipMaxAge = 7 * 24 * time.Hour

// Entry statuses.
const (
	StatusDone     = "done"
	StatusSkipped  = "skipped"
	StatusRejected = "rejected"
	StatusFailed   = "failed"
)

// timeLayout is local time without a zone, as the Python prototype wrote it.
const timeLayout = "2006-01-02T15:04:05"

// Test seams.
var (
	process         = pipeline.Process
	originalFolders = arr.Folders
	sidecarSubtitle = func(video string, l lang.Language) string {
		return media.SidecarSubtitleIn(video, listings.read(filepath.Dir(video)), l)
	}
)

// listings shares one listing of a directory among the videos in it for up
// to a minute, so a season's episodes do not list it once each. It is not
// kept for the whole run: one can last days, and a subtitle Bazarr adds
// meanwhile must reach the video's fingerprint, as it reaches the pipeline.
var listings = dirCache{maxAge: time.Minute}

type dirCache struct {
	maxAge time.Duration
	mu     sync.Mutex
	dirs   map[string]listing
}

type listing struct {
	at      time.Time
	entries []os.DirEntry
}

// read lists dir, or returns its listing read less than maxAge ago; an
// unreadable directory lists as empty.
func (c *dirCache) read(dir string) []os.DirEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if l, ok := c.dirs[dir]; ok && time.Since(l.at) < c.maxAge {
		return l.entries
	}
	entries, _ := os.ReadDir(dir)
	if c.dirs == nil {
		c.dirs = map[string]listing{}
	}
	c.dirs[dir] = listing{time.Now(), entries}
	return entries
}

// reset drops every listing, so none outlives the run.
func (c *dirCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dirs = nil
}

func isVideo(name string) bool { return isMedia(name, VideoExt) }

// isMedia says name has one of exts and is neither a temp file nor macOS's ._ shadow.
func isMedia(name string, exts []string) bool {
	if strings.HasPrefix(name, "._") || pipeline.IsTemp(name) {
		return false
	}
	return slices.Contains(exts, strings.ToLower(filepath.Ext(name)))
}

func hiddenDir(name string) bool { return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "@") }

// eachDir calls fn with every directory under root and its entries, skipping
// hidden and @ directories (Synology's @eaDir and the like).
func eachDir(root string, fn func(dir string, entries []os.DirEntry)) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	fn(root, entries)
	var errs []error
	for _, e := range entries {
		if e.IsDir() && !hiddenDir(e.Name()) {
			// An unreadable subdirectory is passed over, not the rest.
			errs = append(errs, eachDir(filepath.Join(root, e.Name()), fn))
		}
	}
	return errors.Join(errs...)
}

// Videos lists the videos under dirs.
func Videos(dirs []string) []string {
	videos, _, _ := walk(dirs)
	return videos
}

// walk lists the videos under dirs, and the directories it read that hold
// anything at all: only there does a video's absence mean it is gone, since
// a share not mounted yet reads as empty. whole says every directory was
// read and every root held something.
func walk(dirs []string) (videos []string, listed map[string]bool, whole bool) {
	listed, whole = map[string]bool{}, true
	for _, root := range dirs {
		err := eachDir(root, func(dir string, entries []os.DirEntry) {
			if len(entries) > 0 {
				listed[filepath.Clean(dir)] = true
			}
			for _, e := range entries {
				if !e.IsDir() && isVideo(e.Name()) {
					videos = append(videos, filepath.Join(dir, e.Name()))
				}
			}
		})
		if err != nil {
			slog.Warn("library directory cannot be read", "dir", root, "err", err)
		}
		whole = whole && err == nil && listed[filepath.Clean(root)]
	}
	return videos, listed, whole
}

// Orphans lists the lektor tracks in l whose video is gone, for example after
// an upgrade renamed it.
//
// shortcut: only tracks in l are looked at, so after LANGUAGE changes on one
// STATE_DIR the old language's tracks stay; README says to use a new STATE_DIR.
func Orphans(dirs []string, l lang.Language) []string {
	suffix := pipeline.SidecarSuffix(l)
	var out []string
	for _, root := range dirs {
		_ = eachDir(root, func(dir string, entries []os.DirEntry) {
			stems := map[string]bool{}
			for _, e := range entries {
				if !e.IsDir() && (isVideo(e.Name()) || isMedia(e.Name(), fileOnlyExt)) {
					stems[strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))] = true
				}
			}
			for _, e := range entries {
				name := e.Name()
				if e.IsDir() {
					continue
				}
				if strings.HasSuffix(name, suffix) && !stems[strings.TrimSuffix(name, suffix)] {
					out = append(out, filepath.Join(dir, name))
				} else if staleTemp(e) {
					out = append(out, filepath.Join(dir, name))
				}
			}
		})
	}
	return out
}

// Fingerprint changes when the video or its sidecar subtitle in l does.
func Fingerprint(video string, l lang.Language) (string, error) {
	st, err := os.Stat(video)
	if err != nil {
		return "", err
	}
	return fingerprint(video, st, l), nil
}

// fingerprint is Fingerprint of a video already stat'ed as st.
func fingerprint(video string, st os.FileInfo, l lang.Language) string {
	key := fmt.Sprintf("%d:%d", st.Size(), st.ModTime().Unix())
	if side := sidecarSubtitle(video, l); side != "" {
		if sst, err := os.Stat(side); err == nil {
			key += fmt.Sprintf("|%s:%d", filepath.Base(side), sst.ModTime().Unix())
		}
	}
	return key
}

// Entry is what the state remembers about one video.
type Entry struct {
	Key        string           `json:"key"`
	Status     string           `json:"status"`
	At         string           `json:"at"`
	Reason     string           `json:"reason,omitempty"`
	Report     *pipeline.Report `json:"report,omitempty"`
	Attempts   int              `json:"attempts,omitempty"`
	RetryAfter string           `json:"retry_after,omitempty"`
	// TTSFailures counts synthesis failures in a row with this key. They are
	// not attempts (an outage is not the video's fault), but a line the
	// engine always refuses must not keep its video due on every run.
	TTSFailures int `json:"tts_failures,omitempty"`
}

// State is the run state, one JSON file in the state directory.
type State struct {
	path  string
	Items map[string]Entry
	// recovering: a broken state file was set aside (state.json.broken) and
	// no full run has finished since, so a lektor track already next to a
	// video stands in for its lost entry. A state file deleted on purpose
	// leaves no .broken, and everything is voiced again.
	recovering bool
}

// LoadState reads the state file; a missing or broken one starts empty, and
// a broken one is kept as state.json.broken.
func LoadState(dir string) *State {
	s := &State{path: filepath.Join(dir, "state.json"), Items: map[string]Entry{}}
	defer func() { s.recovering = exists(s.brokenPath()) }()
	data, err := os.ReadFile(s.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("state cannot be read, starting empty", "path", s.path, "err", err)
		}
		return s
	}
	if err := json.Unmarshal(data, &s.Items); err != nil {
		slog.Warn("state is not valid JSON, starting empty", "path", s.path, "kept_as", s.brokenPath(), "err", err)
		if err := os.Rename(s.path, s.brokenPath()); err != nil {
			slog.Warn("broken state cannot be set aside", "path", s.path, "err", err)
		}
		s.Items = map[string]Entry{}
	}
	return s
}

func (s *State) brokenPath() string { return s.path + ".broken" }

// recovered ends the recovery after a run that looked at every video and saved the state.
func (s *State) recovered() {
	if s.recovering && os.Remove(s.brokenPath()) == nil {
		slog.Info("state rebuilt after a full run", "removed", s.brokenPath())
		s.recovering = false
	}
}

// Save writes the state through a temporary file, so a crash never leaves
// half a file, and says whether it did.
func (s *State) Save() bool {
	if err := s.save(); err != nil {
		slog.Warn("state cannot be saved", "path", s.path, "err", err)
		return false
	}
	return true
}

func (s *State) save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o750); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.Items, "", " ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) // #nosec G304 -- STATE_DIR, set by the operator
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		// Without it a power cut can leave the rename pointing at an empty file.
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, s.path)
}

// prune forgets the videos gone from a directory listed with something in
// it, such as the old name of an upgraded release. An unread or empty
// directory says nothing, so its entries stay.
func (s *State) prune(videos []string, listed map[string]bool) {
	present := make(map[string]bool, len(videos))
	for _, v := range videos {
		present[v] = true
	}
	for path := range s.Items {
		if listed[filepath.Dir(path)] && !present[path] {
			delete(s.Items, path)
		}
	}
}

// Due reports whether the video should be processed now.
func (s *State) Due(video, key string, now time.Time) bool {
	e, ok := s.Items[video]
	if !ok || e.Key != key {
		return true
	}
	if e.Status == StatusDone || e.Status == StatusSkipped {
		return false
	}
	retry, err := time.ParseInLocation(timeLayout, e.RetryAfter, time.Local)
	return err != nil || !retry.After(now)
}

// Record remembers an outcome; a rejection or failure sets the next retry.
func (s *State) Record(video, key, status string, now time.Time, reason string, report *pipeline.Report) {
	prev := s.Items[video]
	e := Entry{Key: key, Status: status, At: now.Format(timeLayout), Reason: reason, Report: report}
	if status == StatusRejected || status == StatusFailed {
		e.Attempts = 1
		if prev.Key == key {
			e.Attempts = prev.Attempts + 1
		}
		days := DeferDays[min(e.Attempts, len(DeferDays))-1]
		e.RetryAfter = now.AddDate(0, 0, days).Format(timeLayout)
	}
	s.Items[video] = e
}

// RunOnce makes one pass over the library, voicing cfg.VideoConcurrency
// videos at a time so that one's synthesis overlaps another's sync and mix.
// Together they keep to cfg.TTSConcurrency requests in flight.
func RunOnce(ctx context.Context, cfg config.Config, backend tts.Backend, llm *normalize.LLM) {
	started := time.Now()
	if !backend.Available(ctx) {
		slog.Info("TTS backend is not reachable, nothing to do this run", "backend", backend.Name())
		return
	}
	l := cfg.Lang()
	native, err := originalFolders(ctx, arr.Apps(cfg), l.Name)
	if err != nil {
		// Without it an untagged Polish film would get a lektor over its own dialogue.
		slog.Warn("cannot ask which titles are "+l.Name+" productions, nothing to do this run", "err", err)
		return
	}
	for _, orphan := range Orphans(cfg.LibraryDirs, l) {
		slog.Info("removing lektor track with no video", "path", orphan)
		if err := os.Remove(orphan); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("cannot remove lektor track", "path", orphan, "err", err)
		}
	}
	pruneClips(pipeline.ClipsDir(cfg), started.Add(-ClipMaxAge))
	pipeline.RemoveTracks(cfg)
	defer listings.reset()

	// Ending the feed (the deadline, or a failing backend) starts no new
	// video; those under way finish, as they did one at a time.
	feed, stopFeed := context.WithCancel(ctx)
	defer stopFeed()
	if cfg.RunDeadline > 0 {
		var cancel context.CancelFunc
		feed, cancel = context.WithDeadline(feed, started.Add(time.Duration(cfg.RunDeadline)*time.Second))
		defer cancel()
	}
	r := &run{cfg: cfg, backend: tts.Limit(backend, cfg.TTSConcurrency), llm: llm, state: LoadState(cfg.StateDir), stop: stopFeed,
		native: native, asked: len(arr.Apps(cfg)) > 0}
	todo := make(chan string)
	var wg sync.WaitGroup
	for range max(cfg.VideoConcurrency, 1) {
		wg.Go(func() {
			for video := range todo {
				// Checked here rather than when queued, so the quiet
				// period and fingerprint are fresh when the work starts.
				if feed.Err() != nil || r.nativeProduction(video) {
					continue
				}
				if it, ok := r.due(video); ok {
					r.voice(ctx, it)
				}
			}
		})
	}
	videos, listed, whole := walk(cfg.LibraryDirs)
	for _, video := range videos {
		select {
		case todo <- video:
		case <-feed.Done():
		}
		if feed.Err() != nil {
			break
		}
	}
	close(todo)
	wg.Wait()
	if ctx.Err() == nil && errors.Is(feed.Err(), context.DeadlineExceeded) {
		slog.Info("run deadline reached, the rest waits for the next run")
	}
	r.state.prune(videos, listed)
	// A root not mounted yet reads as empty: only a run that saw every video,
	// and kept on disk what it learned, may end the recovery.
	if r.state.Save() && whole && feed.Err() == nil {
		r.state.recovered()
	}
	slog.Info("run finished", "written", r.written, "took", time.Since(started).Round(time.Second).String())
}

// run is one pass's shared state; mu guards state and the counters.
type run struct {
	cfg     config.Config
	backend tts.Backend
	llm     *normalize.LLM
	stop    context.CancelFunc // ends the feed
	native  map[string]bool    // title folders Radarr or Sonarr list as made in the language voiced
	asked   bool               // Radarr or Sonarr were asked, so native is current

	mu          sync.Mutex
	state       *State
	saved       time.Time // the last Save
	written     int
	ttsFailures int
}

// item is a due video with what the state knew of it when it was picked.
type item struct {
	video, key string
	now        time.Time
	prev       Entry
	seen       bool
}

// rerun says the video was rejected or failed before with the same video and
// subtitle, so it will likely be again.
func (it item) rerun() bool {
	return it.seen && it.prev.Key == it.key && (it.prev.Status == StatusRejected || it.prev.Status == StatusFailed)
}

// due picks the video if it should be voiced now.
func (r *run) due(video string) (item, bool) {
	st, err := os.Stat(video)
	if err != nil {
		return item{}, false
	}
	now := time.Now()
	if now.Sub(st.ModTime()) < QuietPeriod {
		// Sonarr or Radarr may still be copying it in; next run.
		return item{}, false
	}
	key := fingerprint(video, st, r.cfg.Lang())
	sidecar := r.cfg.OutputMode != "remux"
	adopt := r.state.recovering && sidecar && voicedBefore(video, r.cfg.Lang())
	r.mu.Lock()
	defer r.mu.Unlock()
	prev, seen := r.state.Items[video]
	if !seen && adopt {
		slog.Debug("kept the lektor track voiced before the state was lost", "video", filepath.Base(video))
		r.state.Record(video, key, StatusDone, now, "", nil)
		return item{}, false
	}
	// nativeProduction let it through, so a title listed as Polish before no
	// longer is (a fixed original language, say): voice it now. Without the
	// lookup configured the old verdict stands.
	wasNative := r.asked && prev.Status == StatusSkipped && prev.Reason == reasonNative(r.cfg.Lang())
	if !wasNative && !r.state.Due(video, key, now) && !(sidecar && prev.Status == StatusDone && !exists(pipeline.SidecarPath(video, r.cfg.Lang()))) {
		return item{}, false
	}
	return item{video: video, key: key, now: now, prev: prev, seen: seen}, true
}

// reasonNative is the skip reason of a production made in l, matched in the
// state: keep it unchanged ("polish production (radarr/sonarr)" for Polish).
func reasonNative(l lang.Language) string {
	return strings.ToLower(l.Name) + " production (radarr/sonarr)"
}

// nativeProduction says whether the video's title was made in the language
// voiced (a Polish film, voicing Polish).
// Such a video is recorded as skipped, and a lektor track voiced before
// Radarr and Sonarr were asked (its audio carried no language) is deleted.
func (r *run) nativeProduction(video string) bool {
	l := r.cfg.Lang()
	if !r.native[arr.TitleFolder(video, r.cfg.LibraryDirs)] {
		return false
	}
	if r.cfg.OutputMode != "remux" {
		if err := os.Remove(pipeline.SidecarPath(video, l)); err == nil {
			slog.Info("removed the lektor track of a "+l.Name+" production", "video", filepath.Base(video))
		}
	}
	key, err := Fingerprint(video, l)
	if err != nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if prev, ok := r.state.Items[video]; ok && prev.Key == key && prev.Status == StatusSkipped && prev.Reason == reasonNative(l) {
		return true
	}
	slog.Info("skipped", "video", filepath.Base(video), "reason", reasonNative(l))
	r.state.Record(video, key, StatusSkipped, time.Now(), reasonNative(l), nil)
	return true
}

// voice runs the pipeline on one video and records the outcome.
func (r *run) voice(ctx context.Context, it item) {
	res, err := safeProcess(ctx, it.video, r.cfg, r.backend, r.llm, pipeline.Options{WaitForSync: it.rerun()})
	if err != nil && ctx.Err() != nil {
		slog.Info("stopped, the video waits for the next run", "video", filepath.Base(it.video))
		return
	}
	// A new release or subtitle that cannot be voiced must not keep the
	// old release's lektor track: it would play out of sync.
	if err != nil && r.cfg.OutputMode != "remux" && it.seen && it.prev.Key != it.key {
		if rmErr := os.Remove(pipeline.SidecarPath(it.video, r.cfg.Lang())); rmErr == nil {
			slog.Info("removed the lektor track of the previous release", "video", filepath.Base(it.video))
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var skip *pipeline.SkipError
	var reject *pipeline.RejectError
	var ttsErr *pipeline.TTSError
	// Only a voiced video proves the engine works: a skip or reject never asks it.
	if err == nil {
		r.ttsFailures = 0
	}
	switch {
	case err == nil:
		r.written++
		r.state.Record(it.video, it.key, StatusDone, it.now, "", &res.Report)
	case errors.As(err, &skip):
		r.state.Record(it.video, it.key, StatusSkipped, it.now, skip.Reason, nil)
	case errors.As(err, &reject):
		slog.Info("rejected", "video", filepath.Base(it.video), "reason", reject.Reason)
		r.state.Record(it.video, it.key, StatusRejected, it.now, reject.Reason, nil)
	case errors.As(err, &ttsErr):
		// Not the video's fault, so not recorded as an attempt: an expired
		// key or a crashed model would otherwise push the whole library
		// onto the 30-day back-off within a few nights. Only after
		// maxTTSFailures of its own, in any runs, does the video back off.
		r.ttsFailures++
		slog.Warn("speech synthesis failed", "video", filepath.Base(it.video), "err", err)
		e := Entry{Key: it.key, At: it.now.Format(timeLayout)}
		if it.prev.Key == it.key {
			e = it.prev
		}
		if e.TTSFailures++; e.TTSFailures >= maxTTSFailures {
			r.state.Record(it.video, it.key, StatusFailed, it.now, err.Error(), nil)
		} else {
			r.state.Items[it.video] = e
		}
		if r.ttsFailures >= maxTTSFailures || !r.backend.Available(ctx) {
			slog.Warn("TTS backend is failing, stopping this run", "failures_in_a_row", r.ttsFailures)
			r.stop()
		}
	default:
		// One broken file must not end the run.
		slog.Error("failed", "video", filepath.Base(it.video), "err", err)
		r.state.Record(it.video, it.key, StatusFailed, it.now, err.Error(), nil)
	}
	// A skip costs only a probe to redo, so a backlog of them is not
	// rewritten after each one; the run's last Save catches up.
	if skip == nil || time.Since(r.saved) >= skipSaveEvery {
		r.state.Save()
		r.saved = time.Now()
	}
}

// skipSaveEvery is how often a run of skips is saved.
const skipSaveEvery = 30 * time.Second

// safeProcess turns a panic inside the pipeline into an error for that video.
func safeProcess(ctx context.Context, video string, cfg config.Config, backend tts.Backend, llm *normalize.LLM, opts pipeline.Options) (res *pipeline.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return process(ctx, video, cfg, backend, llm, opts)
}

// pruneClips deletes cached clips last written before cutoff, so the cache
// holds about a week of work instead of the whole library's.
func pruneClips(dir string, cutoff time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	removed := 0
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || e.IsDir() || !info.ModTime().Before(cutoff) {
			continue
		}
		if os.Remove(filepath.Join(dir, e.Name())) == nil {
			removed++
		}
	}
	if removed > 0 {
		slog.Debug("pruned old clips", "dir", dir, "removed", removed)
	}
}

// Daemon runs on cfg.CronSchedule until ctx ends, or once with RUN_NOW.
func Daemon(ctx context.Context, cfg config.Config, backend tts.Backend, llm *normalize.LLM) error {
	if cfg.RunNow {
		RunOnce(ctx, cfg, backend, llm)
		return nil
	}
	sched, err := cron.ParseStandard(cfg.CronSchedule)
	if err != nil {
		return fmt.Errorf("CRON_SCHEDULE: %w", err)
	}
	for {
		next := sched.Next(time.Now())
		slog.Info("next run", "at", next.Format("2006-01-02 15:04"))
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		RunOnce(ctx, cfg, backend, llm)
	}
}

// staleTemp is a half-written lektor track or remux left by a run that was
// killed (a container restart mid-render). An hour old means no run is still
// writing it: a run starts by cleaning up, and one file never takes that long.
func staleTemp(e os.DirEntry) bool {
	name := e.Name()
	if !pipeline.IsTemp(name) {
		return false
	}
	info, err := e.Info()
	return err == nil && time.Since(info.ModTime()) > time.Hour
}

// QuietPeriod is how long a video must stay untouched before it is voiced, so
// a file still being copied in by an import is never read half-written.
var QuietPeriod = time.Hour

// maxTTSFailures in a row end the run: the backend is broken, not the videos.
const maxTTSFailures = 3

// voicedBefore says the video's lektor track was written after the video and
// its sidecar subtitle in l last changed.
func voicedBefore(video string, l lang.Language) bool {
	track, err := os.Stat(pipeline.SidecarPath(video, l))
	if err != nil {
		return false
	}
	for _, p := range []string{video, sidecarSubtitle(video, l)} {
		if p == "" {
			continue
		}
		if st, err := os.Stat(p); err != nil || !track.ModTime().After(st.ModTime()) {
			return false
		}
	}
	return true
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

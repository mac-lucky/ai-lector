// Package pipeline turns one video's Polish subtitle into a lektor track.
package pipeline

import (
	"context"
	"crypto/sha1" // #nosec G505 -- names a work directory, not a security check
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mac-lucky/ai-lector/internal/config"
	"github.com/mac-lucky/ai-lector/internal/lang"
	"github.com/mac-lucky/ai-lector/internal/media"
	"github.com/mac-lucky/ai-lector/internal/mix"
	"github.com/mac-lucky/ai-lector/internal/normalize"
	"github.com/mac-lucky/ai-lector/internal/schedule"
	"github.com/mac-lucky/ai-lector/internal/subs"
	"github.com/mac-lucky/ai-lector/internal/syncer"
	"github.com/mac-lucky/ai-lector/internal/tts"
	"github.com/mac-lucky/ai-lector/internal/vad"
)

// SidecarSuffix names the lektor track in l written next to a video.
func SidecarSuffix(l lang.Language) string { return "." + l.Code + ".lektor.mka" }

// SkipError: nothing to do for this video by design (it has Polish audio, for one).
type SkipError struct{ Reason string }

func (e *SkipError) Error() string { return e.Reason }

// RejectError: this video cannot be voiced now; a later retry may help.
type RejectError struct{ Reason string }

func (e *RejectError) Error() string { return e.Reason }

// TTSError: the speech engine failed. The runner tells it apart from a
// problem with the video, because it may mean the engine went away.
type TTSError struct {
	Err   error
	Clips []string // the cached clips ffmpeg could not read, if that was the failure
}

func (e *TTSError) Error() string { return "tts: " + e.Err.Error() }
func (e *TTSError) Unwrap() error { return e.Err }

// Options for previews: render only [Start, Start+Length) into Out.
type Options struct {
	Start  float64
	Length float64 // 0: the whole video
	Out    string  // "": the sidecar next to the video
	// WaitForSync synthesizes only after the sync: a rerun of a video rejected
	// or failed with the same inputs would likely spend its early requests on
	// a track that is never written.
	WaitForSync bool
	// ByHand is an `ai-lector file` run, which may run beside the daemon in
	// its container. It works in a scratch directory of its own, and releases
	// its clips, unreadable ones too, without deleting them: clip holds are
	// per process, so the daemon may be decoding a clip this run thinks no
	// one holds.
	ByHand bool
}

func (o Options) preview() bool { return o.Length > 0 }

// Result of a successful run.
type Result struct {
	Output string
	Report Report
}

// Report is what one run found and did; the runner keeps it in its state file.
type Report struct {
	Subtitle    string  `json:"subtitle"`
	SyncMethod  string  `json:"sync_method"`
	SyncScore   float64 `json:"sync_score"`
	SyncOffset  float64 `json:"sync_offset,omitempty"`
	SyncScale   float64 `json:"sync_scale,omitempty"`
	SyncPieces  int     `json:"sync_pieces,omitempty"`
	SyncDetails string  `json:"sync_details,omitempty"`
	PastEnd     int     `json:"past_end,omitempty"` // cues starting after the video's end, before the sync
	VoiceRMS    float64 `json:"voice_rms"`
	Cues        int     `json:"cues"`
	Late        int     `json:"late"`
	SpedUp      int     `json:"sped_up"`
}

func (r *Report) setSync(s syncer.Report) {
	r.SyncMethod, r.SyncScore, r.SyncOffset = s.Method, round3(s.Score), round3(s.Offset)
	r.SyncScale, r.SyncPieces, r.SyncDetails = s.Scale, s.Pieces, s.Details
}

// SidecarPath is where the lektor track in l of a video goes.
func SidecarPath(video string, l lang.Language) string {
	return strings.TrimSuffix(video, filepath.Ext(video)) + SidecarSuffix(l)
}

// previewPath is where a preview goes when no Out is given. It is not the
// sidecar name, so a two-minute preview never stands in for the full track.
func previewPath(video string) string {
	return strings.TrimSuffix(video, filepath.Ext(video)) + ".lektor-preview.mka"
}

// tempMarker is in the name of every file this package writes next to a
// video before renaming it into place.
const tempMarker = ".lektor-part"

// partSeq makes every partPath of this process unique.
var partSeq atomic.Int64

// partPath is the temporary name a file is written under before the rename.
// It is unique to the writer: two videos voiced at once can share a target
// (Movie.mkv and Movie.mp4 share a sidecar), and two ffmpeg -y writing one
// file would interleave their output.
func partPath(target string) string {
	ext := filepath.Ext(target)
	return fmt.Sprintf("%s%s.%d-%d%s", strings.TrimSuffix(target, ext), tempMarker, os.Getpid(), partSeq.Add(1), ext)
}

// IsTemp reports a file name partPath made: a half-written track or remux
// that a killed run may have left behind.
func IsTemp(name string) bool { return strings.Contains(name, tempMarker+".") }

// destination is where the track goes, and whether it is muxed into the video.
func destination(video string, cfg config.Config, opts Options) (string, bool) {
	switch {
	case opts.Out != "":
		return opts.Out, false
	case opts.preview():
		return previewPath(video), false
	case cfg.OutputMode == "remux":
		return video, true
	default:
		return SidecarPath(video, cfg.Lang()), false
	}
}

// trackFile is the name, in a video's work directory, of its original track
// decoded for the mix.
const trackFile = "original.f32"

// byHandDir holds the scratch directories of `ai-lector file` runs.
const byHandDir = "file"

// RemoveTracks deletes decoded tracks a killed run left in the work
// directories (~1.4 GB an hour of video each); call it when none of this
// process's videos is being voiced. Only tracks an hour old go: a `file` run
// in the same container may be voicing a video right now.
func RemoveTracks(cfg config.Config) {
	cutoff := time.Now().Add(-time.Hour)
	for _, pattern := range []string{filepath.Join(cfg.WorkDir, "*", trackFile), filepath.Join(cfg.WorkDir, byHandDir, "*", trackFile)} {
		found, _ := filepath.Glob(pattern)
		for _, f := range found {
			if st, err := os.Stat(f); err == nil && st.ModTime().Before(cutoff) && os.Remove(f) == nil {
				slog.Info("removed a decoded track a stopped run left", "path", f)
			}
		}
	}
}

// ClipsDir is the clip cache every video shares: a rerun after a failure,
// or a remix with other settings, does not synthesize the lines again.
func ClipsDir(cfg config.Config) string { return filepath.Join(cfg.WorkDir, "clips") }

// workDir is the scratch directory of one video, keyed by its path; a `file`
// run's is apart, so it never shares one with the daemon voicing that video.
func workDir(cfg config.Config, video string, byHand bool) string {
	sum := sha1.Sum([]byte(video)) // #nosec G401 -- names a work directory, not a security check
	name := hex.EncodeToString(sum[:])[:16]
	if byHand {
		return filepath.Join(cfg.WorkDir, byHandDir, name)
	}
	return filepath.Join(cfg.WorkDir, name)
}

// Process voices one video and writes its lektor track.
func Process(ctx context.Context, video string, cfg config.Config, backend tts.Backend, llm *normalize.LLM, opts Options) (*Result, error) {
	work := workDir(cfg, video, opts.ByHand)
	if err := os.MkdirAll(work, 0o750); err != nil {
		return nil, err
	}
	if !cfg.KeepWork {
		// The shared clip cache lives outside work and stays.
		defer func() { _ = os.RemoveAll(work) }()
	}
	return process(ctx, video, cfg, backend, llm, opts, work)
}

// Subject is a video that passed Check: its probe, the index among audio
// streams of the track to voice over, and its subtitle in the language voiced.
type Subject struct {
	Info   *media.Info
	Audio  int
	Cues   []subs.Cue // nil when Check was told not to extract an embedded subtitle
	Source string
	// Dropped is how many cues start after the video ends as the file is
	// timed, before any sync (subs.Overrun); Cues still holds them.
	Dropped int
}

// Check runs the cheap tests that decide whether a video can be voiced, up to
// the subtitle's sanity check, and returns a SkipError or RejectError when it
// cannot. With work == "" an embedded subtitle is found but not extracted
// (that reads the whole file), and Cues stays nil. l is the language voiced.
func Check(ctx context.Context, video, work string, l lang.Language) (*Subject, error) {
	info, err := media.Probe(ctx, video)
	if err != nil {
		return nil, fmt.Errorf("probe: %w", err)
	}
	if info.HasAudioIn(l) {
		return nil, &SkipError{"already has " + l.Name + " audio"}
	}
	aidx := info.OriginalAudio(l)
	if aidx < 0 {
		return nil, &SkipError{"no audio track to put a lektor over"}
	}
	subj := &Subject{Info: info, Audio: aidx}
	if side := media.SidecarSubtitle(video, l); side != "" {
		cues, err := readSRT(side, l)
		if err != nil {
			return nil, err
		}
		subj.Cues, subj.Source = cues, filepath.Base(side)
	} else {
		idx := info.EmbeddedSubtitle(l)
		if idx < 0 {
			return nil, &SkipError{"no " + l.Name + " subtitle"}
		}
		subj.Source = fmt.Sprintf("embedded subtitle #%d", idx)
		if work == "" {
			return subj, nil
		}
		dst := filepath.Join(work, embeddedFile)
		if err := media.ExtractSubtitle(ctx, video, idx, dst); err != nil {
			return nil, fmt.Errorf("extract subtitle #%d: %w", idx, err)
		}
		if subj.Cues, err = readSRT(dst, l); err != nil {
			return nil, err
		}
	}
	if subj.Dropped, err = gate(subj.Cues, info, subj.Source); err != nil {
		return nil, err
	}
	return subj, nil
}

// embeddedFile is the name, in a video's work directory, of its embedded
// subtitle written out as SRT.
const embeddedFile = "embedded.srt"

// gate rejects a subtitle whose timing cannot be right, and says how many of
// its cues start after the video ends. Those only pass the gate here: the
// cues stay whole, since the sync may move a late or rescaled file's last
// lines back inside the video, and drops on its own whatever still lands
// outside the audio.
func gate(cues []subs.Cue, info *media.Info, source string) (int, error) {
	inside, dropped := subs.Overrun(cues, info.Duration())
	if reason := subs.Problem(inside, info.Duration()); reason != "" {
		return dropped, &RejectError{source + ": " + reason}
	}
	return dropped, nil
}

// readSRT reads a subtitle file; l gives the code page of one that is not UTF-8.
func readSRT(path string, l lang.Language) ([]subs.Cue, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- a subtitle next to the video, or one we extracted
	if err != nil {
		return nil, err
	}
	return subs.ParseSRT(data, l.Charset), nil
}

func process(ctx context.Context, video string, cfg config.Config, backend tts.Backend, llm *normalize.LLM, opts Options, work string) (_ *Result, err error) {
	before, err := os.Stat(video)
	if err != nil {
		return nil, err
	}
	// A whole file's embedded subtitle comes out of the audio decode below,
	// not a read of its own; a scene needs its cues' times before that.
	checkWork := ""
	if opts.preview() {
		checkWork = work
	}
	subj, err := Check(ctx, video, checkWork, cfg.Lang())
	if err != nil {
		return nil, err
	}
	info, aidx, cues, source := subj.Info, subj.Audio, subj.Cues, subj.Source
	var embedded media.Subtitle
	if cues == nil {
		embedded = media.Subtitle{Index: info.EmbeddedSubtitle(cfg.Lang()), Out: filepath.Join(work, embeddedFile)}
	}
	report := Report{Subtitle: source, PastEnd: subj.Dropped}
	target, inPlace := destination(video, cfg, opts)

	var start, length float64
	if opts.preview() {
		start, length = opts.Start, opts.Length
		cues = window(cues, start, length)
		if len(cues) == 0 {
			return nil, &RejectError{fmt.Sprintf("%s has no lines between %.0fs and %.0fs", source, start, start+length)}
		}
	}

	// Edge reads the lines while ffmpeg reads the file, minutes for a film off
	// the array. Clips depend only on the text, and the sync below changes
	// few of them (Clean joins lines by their gaps), so the request after it
	// makes what differs and finds the rest cached. An LLM rewrite fits lines
	// to their synced slots, so it waits.
	var early *earlySynth
	if llm == nil && !opts.WaitForSync && embedded.Out == "" {
		// Not the lines past the end: the sync drops most of them.
		inside, _ := subs.Overrun(cues, info.Duration())
		_, texts := readable(inside, cfg.Language)
		early = startEarly(ctx, backend, texts, ClipsDir(cfg), cfg.TTSConcurrency)
		// Rejected or failed: the clips stay, for a rerun with the same lines.
		defer early.finish(false)
	}

	// The mix reads the original from this copy, not the video again.
	track := filepath.Join(work, trackFile)
	defer func() { _ = os.Remove(track) }() // ~1.4 GB an hour, even with KEEP_WORK
	pcm, err := media.SpeechPCM(ctx, video, aidx, start, length, info.Duration(), track, embedded)
	if err != nil {
		return nil, fmt.Errorf("decode speech: %w", err)
	}
	if embedded.Out != "" {
		if cues, err = readSRT(embedded.Out, cfg.Lang()); err != nil {
			return nil, err
		}
		if report.PastEnd, err = gate(cues, info, source); err != nil {
			return nil, err
		}
	}
	mask, err := vad.SpeechMask(pcm)
	if err != nil {
		return nil, fmt.Errorf("speech detection: %w", err)
	}

	if cfg.Sync {
		// The mask starts at the window, so the cues are measured from there too.
		aligned, r := syncer.Align(shift(cues, -start), mask)
		// A preview window says little about the whole file: report, never reject.
		if !opts.preview() && !syncer.Acceptable(r, cfg.MinSyncScore) {
			fixed, fr, ok := viaEnglish(video, cues, mask, cfg.MinSyncScore, cfg.Lang())
			if !ok {
				return nil, &RejectError{fmt.Sprintf("%s does not line up with the speech (score %.3f, %s)", source, r.Score, r.Method)}
			}
			aligned, r = fixed, fr
		}
		report.setSync(r)
		cues = shift(aligned, start)
	} else {
		// Nothing else drops them without the sync.
		cues, _ = subs.Overrun(cues, info.Duration())
		report.SyncMethod = "off"
		report.SyncScore = round3(syncer.Measure(shift(cues, -start), mask))
	}

	voiceRMS := voiceLevel(pcm, mask, cfg.VoiceLevel)
	report.VoiceRMS = round3(voiceRMS)
	pcm = nil // up to a few hundred MB for a film; not needed past this point

	cues, texts := readable(cues, cfg.Language)
	if llm != nil {
		if rewritten := llm.Rewrite(ctx, texts, schedule.CharLimits(cues, texts, cfg.MaxTempo)); len(rewritten) == len(texts) {
			texts = rewritten
		}
	}
	cues, texts = dropEmpty(cues, texts)
	if len(cues) == 0 {
		return nil, &RejectError{"nothing left to read after cleanup"}
	}

	if err := early.wait(); err != nil && ctx.Err() == nil {
		// The engine may have been refusing only while the file was read; the
		// request below asks again for what is missing, and its retries decide.
		slog.Warn("early synthesis failed, retrying after the sync", "video", filepath.Base(video), "err", err)
	}
	paths, err := tts.SynthTo(ctx, backend, texts, ClipsDir(cfg), cfg.TTSConcurrency)
	if err != nil {
		return nil, &TTSError{Err: err}
	}
	removeClips := !cfg.KeepWork && !opts.ByHand
	// paths holds every clip the track needs now; what only the early texts
	// used (a join the sync undid) goes.
	early.finish(removeClips)
	// The clips stay after a failure, for the rerun; once the track exists
	// they are only disk. A GPU model's WAV clips run to ~40 MB an episode,
	// which over a night of backlog would fill the cache drive appdata sits
	// on. A clip another video still holds stays until that one is done.
	written := false
	defer func() {
		tts.Release(paths, written && removeClips)
		// Deleted only now this video's holds are gone, and only if no other
		// video holds them, so the next run synthesizes them again instead of
		// failing on them forever. Not by hand: the daemon beside it may hold
		// them, and heals them the same way if they really are broken.
		var te *TTSError
		if errors.As(err, &te) && !opts.ByHand {
			tts.RemoveUnheld(te.Clips...)
		}
	}()

	base := baseTempo(backend, cfg)
	clips := make([][]int16, len(paths))
	if err := decodeClips(ctx, paths, clips, all(len(paths)), func(int) float64 { return base }); err != nil {
		return nil, err
	}
	durations := make([]float64, len(clips))
	for i, c := range clips {
		durations[i] = float64(len(c)) / media.Rate
	}
	placements := schedule.Place(cues, durations, cfg.VoiceLag, cfg.MaxTempo)

	// Lines that must be read faster are decoded again from the source clip,
	// so atempo runs once on the original rather than on a resample.
	var fast []int
	for i, p := range placements {
		if p.Tempo > 1+media.TempoEpsilon {
			fast = append(fast, i)
		}
		if p.Late > cfg.MaxLag {
			report.Late++
		}
	}
	if err := decodeClips(ctx, paths, clips, fast, func(i int) float64 { return base * placements[i].Tempo }); err != nil {
		return nil, err
	}
	report.Cues, report.SpedUp = len(cues), len(fast)

	tmp := partPath(target)
	if inPlace {
		tmp = filepath.Join(work, "lektor.mka")
	}
	err = mix.Render(ctx, mix.Options{
		Track:    track,
		Out:      tmp,
		Tag:      cfg.Lang().Tag,
		Duck:     cfg.DuckGain,
		Ramp:     cfg.Ramp,
		VoiceRMS: voiceRMS,
		Start:    start,
	}, placements, clips)
	if err != nil {
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("render: %w", err)
	}
	if inPlace {
		err = remux(ctx, video, tmp, cfg.Lang().Tag, before)
	} else {
		err = os.Rename(tmp, target)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}

	written = true

	slog.Info("lektor track written", "video", filepath.Base(video), "lines", report.Cues, "late", report.Late,
		"sped_up", report.SpedUp, "sync", report.SyncMethod, "score", report.SyncScore)
	return &Result{Output: target, Report: report}, nil
}

// readable cleans the cues for reading aloud and returns them with the text
// each one is read as (empty for a line Rules leaves nothing of).
func readable(cues []subs.Cue, code string) ([]subs.Cue, []string) {
	cues = subs.Clean(cues)
	texts := make([]string, len(cues))
	for i, c := range cues {
		texts[i] = normalize.Rules(c.Text, code)
	}
	return cues, texts
}

// earlySynth synthesizes a video's lines before its sync is done.
type earlySynth struct {
	cancel context.CancelFunc
	done   chan struct{}
	paths  []string // held until finish; nil when SynthTo failed (it released them)
	err    error
	ended  bool
}

func startEarly(ctx context.Context, b tts.Backend, texts []string, dir string, n int) *earlySynth {
	var lines []string
	for _, t := range texts {
		if t != "" {
			lines = append(lines, t)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	e := &earlySynth{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(e.done)
		e.paths, e.err = tts.SynthTo(ctx, b, lines, dir, n)
	}()
	return e
}

// wait blocks until the early synthesis is through, so the request after the
// sync does not ask for lines still in flight, and returns its error, if any.
func (e *earlySynth) wait() error {
	if e == nil {
		return nil
	}
	<-e.done
	return e.err
}

// finish stops the early synthesis, waits for it and ends its hold on the
// clips; with remove, a clip no video holds any more is deleted. Only the
// first call counts.
func (e *earlySynth) finish(remove bool) {
	if e == nil || e.ended {
		return
	}
	e.ended = true
	e.cancel()
	<-e.done
	tts.Release(e.paths, remove)
}

// window keeps the cues inside [start, start+length), for a preview of one scene.
func window(cues []subs.Cue, start, length float64) []subs.Cue {
	var out []subs.Cue
	for _, c := range cues {
		if c.Start >= start && c.End <= start+length {
			out = append(out, c)
		}
	}
	return out
}

// shift returns a copy of the cues moved by `by` seconds.
func shift(cues []subs.Cue, by float64) []subs.Cue {
	out := make([]subs.Cue, len(cues))
	for i, c := range cues {
		out[i] = subs.Cue{Start: c.Start + by, End: c.End + by, Text: c.Text}
	}
	return out
}

// dropEmpty drops the cues whose text came out empty.
func dropEmpty(cues []subs.Cue, texts []string) ([]subs.Cue, []string) {
	var keptCues []subs.Cue
	var keptTexts []string
	for i, t := range texts {
		if strings.TrimSpace(t) != "" {
			keptCues = append(keptCues, cues[i])
			keptTexts = append(keptTexts, t)
		}
	}
	return keptCues, keptTexts
}

// voiceLevel is the RMS the lektor is mixed at: a little above the speech it
// talks over, measured where the mask says speech. fallback is for audio
// with no speech found at all.
func voiceLevel(pcm []int16, mask []bool, fallback float64) float64 {
	const frame = media.SpeechRate / vad.Hz
	var sum float64
	n := 0
	for i, speech := range mask {
		end := (i + 1) * frame
		if end > len(pcm) {
			break
		}
		if !speech {
			continue
		}
		for _, s := range pcm[i*frame : end] {
			v := float64(s) / 32768
			sum += v * v
		}
		n += frame
	}
	if n == 0 {
		return fallback
	}
	return min(max(math.Sqrt(sum/float64(n))*1.6, 0.04), 0.2)
}

// baseTempo is the speed every clip is decoded at: TTS_RATE when the engine
// does not apply it itself.
func baseTempo(backend tts.Backend, cfg config.Config) float64 {
	if backend.AppliesRate() {
		return 1
	}
	return cfg.TTSRate
}

// all is the indexes 0..n-1.
func all(n int) []int {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	return idx
}

// decodeClips decodes paths[i] at tempo(i) into clips[i] for every i in idx,
// a few ffmpeg processes at a time. Writing into clips in place lets a
// sped-up decode replace its first version as it lands, instead of holding
// both for every line. Every cached clip ffmpeg cannot read is named in the
// TTSError, so one attempt clears them all; the caller deletes them once no
// video holds them.
func decodeClips(ctx context.Context, paths []string, clips [][]int16, idx []int, tempo func(int) float64) error {
	errs := make([]error, len(paths))
	sem := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for _, i := range idx {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			clip, err := media.DecodeClip(ctx, paths[i], tempo(i))
			if err != nil && ctx.Err() == nil {
				// A timeout or a failed fork under load passes on a second try.
				clip, err = media.DecodeClip(ctx, paths[i], tempo(i))
			}
			if err != nil {
				errs[i] = err
				return
			}
			clips[i] = clip
		})
	}
	wg.Wait()
	var bad []string
	var first error
	for _, i := range idx {
		if errs[i] != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if errs[i] != nil && !slices.Contains(bad, paths[i]) {
			if first == nil {
				first = fmt.Errorf("clip %s is not audio ffmpeg can read: %w", filepath.Base(paths[i]), errs[i])
			}
			bad = append(bad, paths[i])
		}
	}
	if bad == nil {
		return nil
	}
	if len(bad) > 1 {
		first = fmt.Errorf("%w (%d clips in all)", first, len(bad))
	}
	return &TTSError{Err: first, Clips: bad}
}

// remux rewrites the video with the lektor as an extra, non-default Polish
// track. The video must be the same file, unchanged, from before the render
// until the rename: an import or upgrade landing meanwhile would otherwise be
// replaced by a copy of a half-written or outdated file.
func remux(ctx context.Context, video, lektor, tag string, before os.FileInfo) error {
	if err := unchanged(video, before); err != nil {
		return err
	}
	info, err := media.Probe(ctx, video)
	if err != nil {
		return fmt.Errorf("probe before remux: %w", err)
	}
	tmp := partPath(video)
	if err := media.Remux(ctx, video, lektor, tmp, tag, info); err != nil {
		return fmt.Errorf("remux: %w", err)
	}
	if err := unchanged(video, before); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, video)
}

func unchanged(video string, before os.FileInfo) error {
	now, err := os.Stat(video)
	if err != nil {
		return err
	}
	if !os.SameFile(before, now) || now.Size() != before.Size() || !now.ModTime().Equal(before.ModTime()) {
		return &RejectError{"the video changed while it was being voiced"}
	}
	return nil
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

// viaEnglish places the Polish cues by way of the English subtitle next to the
// video, when the speech alone was not clear enough. Episodes cut differently
// from the Polish file's source (a missing scene, a recap) show this: the
// English subtitle of the same release usually lines up with the audio, and
// subtitle against subtitle finds the cuts the speech could not confirm.
func viaEnglish(video string, cues []subs.Cue, mask []bool, minimum float64, l lang.Language) ([]subs.Cue, syncer.Report, bool) {
	path := media.Sidecar(video, "en", "eng", "english")
	if path == "" {
		return nil, syncer.Report{}, false
	}
	en, err := readSRT(path, l)
	if err != nil {
		return nil, syncer.Report{}, false
	}
	ref, rr := syncer.Align(en, mask)
	if !syncer.Acceptable(rr, minimum) {
		return nil, syncer.Report{}, false
	}
	out, r := syncer.AlignTo(cues, ref, mask)
	if !syncer.Acceptable(r, minimum) {
		return nil, syncer.Report{}, false
	}
	slog.Info("subtitle placed through the English one", "video", filepath.Base(video), "score", round3(r.Score), "pieces", r.Pieces)
	return out, r, true
}

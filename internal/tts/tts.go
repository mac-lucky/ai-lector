// Package tts turns cue texts into audio clips through one of several engines.
//
// Clips are cached on disk by a hash of the text and the voice, so a rerun
// after a failure, or a remix with other settings, does not synthesize them again.
package tts

import (
	"context"
	"crypto/sha1" // #nosec G505 -- cache key, not security
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Settings the backends read.
type Settings struct {
	Backend     string // "http", "azure" or "edge"
	URL         string // http: base URL serving /health and /v1/audio/speech
	APIKey      string // http: sent as a bearer token when set; not part of a clip's identity
	Model       string
	Voice       string // e.g. pl-PL-MarekNeural
	Rate        float64
	TimeoutSec  int
	AzureRegion string
	AzureKey    string
}

func (s Settings) timeout() time.Duration {
	if s.TimeoutSec <= 0 {
		return 120 * time.Second
	}
	return time.Duration(s.TimeoutSec) * time.Second
}

// Backend synthesizes one text to an audio file's bytes (any format ffmpeg reads).
type Backend interface {
	Name() string
	Ext() string
	// AppliesRate is false when the engine ignores Settings.Rate, so the
	// caller speeds clips up itself.
	AppliesRate() bool
	Available(ctx context.Context) bool
	Synth(ctx context.Context, text string) ([]byte, error)
	// Identity is what, besides the text, decides how a clip sounds (cache key).
	Identity() string
}

// Batcher is a Backend that reads many texts in one request, for engines
// that limit requests rather than text.
type Batcher interface {
	Backend
	// BatchBytes is how much text one request takes.
	BatchBytes() int
	// SynthBatch returns clips for a prefix of texts; when that is short,
	// texts[len(clips)] cannot go in a batch and is read alone.
	SynthBatch(ctx context.Context, texts []string) ([][]byte, error)
}

// Limit shares n request slots among every caller of b, so videos voiced at
// the same time together keep to n requests in flight. A retry's pause holds
// no slot.
func Limit(b Backend, n int) Backend {
	l := &limited{Backend: b, slots: make(chan struct{}, max(n, 1))}
	if bb, ok := b.(Batcher); ok {
		return &limitedBatcher{limited: l, batcher: bb}
	}
	return l
}

type limited struct {
	Backend
	slots chan struct{}
}

func (l *limited) acquire(ctx context.Context) error {
	select {
	case l.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (l *limited) Synth(ctx context.Context, text string) ([]byte, error) {
	if err := l.acquire(ctx); err != nil {
		return nil, err
	}
	defer func() { <-l.slots }()
	return l.Backend.Synth(ctx, text)
}

type limitedBatcher struct {
	*limited
	batcher Batcher
}

func (l *limitedBatcher) BatchBytes() int { return l.batcher.BatchBytes() }

func (l *limitedBatcher) SynthBatch(ctx context.Context, texts []string) ([][]byte, error) {
	if err := l.acquire(ctx); err != nil {
		return nil, err
	}
	defer func() { <-l.slots }()
	return l.batcher.SynthBatch(ctx, texts)
}

// maxBatch caps the lines in one request, so that a retry, or a line read
// alone, costs little and a request ends well inside the timeout.
const maxBatch = 40

// New returns the backend Settings.Backend names.
func New(s Settings) (Backend, error) {
	switch s.Backend {
	case "http":
		return newHTTP(s), nil
	case "azure":
		return newAzure(s), nil
	case "edge":
		return newEdge(s), nil
	}
	return nil, fmt.Errorf("unknown TTS backend %q (want http, azure or edge)", s.Backend)
}

// identity is shared by every backend: the engine, model and voice, plus the
// rate where the engine applies it. Where the caller speeds clips up instead,
// the clip does not depend on the rate, so a new TTS_RATE keeps the cache.
func identity(b Backend, s Settings) string {
	if !b.AppliesRate() {
		// The engine behind an http URL is whatever that server runs, and the
		// model name is often left empty, so the server is part of the key:
		// two engines answering with the same voice name must not share clips.
		return fmt.Sprintf("%s|%s|%s|%s", b.Name(), s.URL, s.Model, s.Voice)
	}
	return fmt.Sprintf("%s|%s|%s|%.2f", b.Name(), s.Model, s.Voice, s.Rate)
}

// percent is a rate as SSML prosody wants it: 1.1 -> "+10%".
func percent(rate float64) string {
	return fmt.Sprintf("%+d%%", int(math.RoundToEven((rate-1)*100)))
}

// xmlText escapes what SSML text may not hold raw.
var xmlText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// retryDelay is the first pause between attempts; it doubles after each.
var retryDelay = 2 * time.Second

// maxRetryAfter caps how long an engine's Retry-After may hold up a run.
const maxRetryAfter = time.Minute

// retryAfterError is a refusal that says how long to wait before the next attempt.
type retryAfterError struct {
	err   error
	after time.Duration
}

func (e *retryAfterError) Error() string { return e.err.Error() }
func (e *retryAfterError) Unwrap() error { return e.err }

// retryAfter reads a Retry-After header given in seconds; 0 when absent or a date.
func retryAfter(h http.Header) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After")))
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

const attempts = 4

// minAudio is the least a real clip weighs; less is an engine's empty answer.
const minAudio = 100

// SynthTo returns a clip path in cacheDir for every text, synthesizing (with
// retries and up to concurrency at once) only what is not cached yet.
func SynthTo(ctx context.Context, b Backend, texts []string, cacheDir string, concurrency int) ([]string, error) {
	if err := os.MkdirAll(cacheDir, 0o750); err != nil {
		return nil, err
	}
	id := b.Identity()
	now := time.Now()
	paths := make([]string, len(texts))
	for i, t := range texts {
		sum := sha1.Sum([]byte(id + "|" + t)) // #nosec G401 -- cache key, not security
		paths[i] = filepath.Join(cacheDir, hex.EncodeToString(sum[:])+"."+b.Ext())
	}
	// Held before the cache is looked at, so no other video's Release can
	// delete a clip between this one finding it and decoding it.
	hold(paths)
	var todo []job
	queued := map[string]bool{}
	for i, t := range texts {
		if queued[paths[i]] {
			continue
		}
		// A hit gets a fresh mtime: the runner prunes clips by age, and a clip
		// still in use must not look stale. One that cannot be touched is
		// synthesized again, which writes a fresh file too.
		if err := os.Chtimes(paths[i], now, now); err == nil {
			continue
		}
		queued[paths[i]] = true
		todo = append(todo, job{t, paths[i]})
	}
	if len(todo) == 0 {
		return paths, nil
	}
	groups := batches(todo, 1, math.MaxInt)
	if bb, ok := b.(Batcher); ok {
		groups = batches(todo, maxBatch, bb.BatchBytes())
	}
	slog.Info("synthesizing clips", "todo", len(todo), "total", len(texts), "requests", len(groups), "backend", b.Name())

	// The first failure stops the rest: four retries already failed, so the
	// engine is down or refusing, and what finished stays cached.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	work := make(chan []job)
	var wg sync.WaitGroup
	var alone atomic.Int64
	for range max(concurrency, 1) {
		wg.Go(func() {
			for g := range work {
				if err := synthGroup(ctx, b, g, &alone); err != nil {
					cancel(err)
				}
			}
		})
	}
feed:
	for _, g := range groups {
		select {
		case work <- g:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	if n := alone.Load(); n > 0 {
		slog.Info("lines a batch could not place were read alone", "lines", n, "of", len(todo), "backend", b.Name())
	}
	if err := context.Cause(ctx); err != nil {
		Release(paths, false)
		return nil, err
	}
	return paths, nil
}

// holds counts, per cached clip, the videos using it right now.
var holds = struct {
	sync.Mutex
	n map[string]int
}{n: map[string]int{}}

func hold(paths []string) {
	holds.Lock()
	defer holds.Unlock()
	for _, p := range paths {
		holds.n[p]++
	}
}

// Release ends a video's hold on the clips SynthTo returned it. With remove,
// a clip no other video holds is deleted: two videos voiced at once share
// clips (the same short line is one file), and the one that finishes first
// must not delete what the other is still decoding.
func Release(paths []string, remove bool) {
	holds.Lock()
	defer holds.Unlock()
	for _, p := range paths {
		if holds.n[p]--; holds.n[p] > 0 {
			continue
		}
		delete(holds.n, p)
		if remove {
			_ = os.Remove(p)
		}
	}
}

// RemoveUnheld deletes the clips no running video holds, such as ones ffmpeg
// could not read, so the next video that needs one synthesizes it again. A
// clip still held stays; a holder that cannot read it either deletes it the
// same way once done with it.
func RemoveUnheld(paths ...string) {
	holds.Lock()
	defer holds.Unlock()
	for _, p := range paths {
		if p != "" && holds.n[p] == 0 {
			_ = os.Remove(p)
		}
	}
}

type job struct{ text, path string }

// batches splits jobs into requests of up to lines lines and size bytes of text.
func batches(todo []job, lines, size int) [][]job {
	var groups [][]job
	first, used := 0, 0
	for i, j := range todo {
		n := len(j.text) + 1
		if i > first && (i-first == lines || used+n > size) {
			groups = append(groups, todo[first:i])
			first, used = i, 0
		}
		used += n
	}
	if first < len(todo) {
		groups = append(groups, todo[first:])
	}
	return groups
}

// maxMisses batches in a row that place no line end batching for a group:
// the engine's replies cannot be cut (its metadata changed, say), and going
// on would send every line once alone and again in each retried batch.
const maxMisses = 2

// synthGroup reads one request's jobs: in batches where the backend takes
// them, with each line a batch cannot place read alone and counted in alone.
func synthGroup(ctx context.Context, b Backend, group []job, alone *atomic.Int64) error {
	bb, batcher := b.(Batcher)
	batching, misses := batcher, 0
	for len(group) > 0 {
		n, tried := 0, batching && len(group) > 1
		if tried {
			var err error
			if n, err = synthBatch(ctx, bb, group); err != nil {
				return err
			}
			if n == 0 {
				misses++
			} else {
				misses = 0
			}
			if misses == maxMisses {
				slog.Warn("batches cannot be cut into lines, reading the rest alone", "backend", b.Name(), "lines", len(group))
				batching = false
			}
		}
		if n < len(group) {
			// A last group of one line was never offered to a batch.
			if tried || batcher && !batching {
				slog.Debug("line read alone", "text", short(group[n].text, 40))
				alone.Add(1)
			}
			if err := synthOne(ctx, b, group[n].text, group[n].path); err != nil {
				return err
			}
			n++
		}
		group = group[n:]
	}
	return nil
}

// synthBatch reads jobs in one request and saves the clips it returns; it
// says how many that was.
func synthBatch(ctx context.Context, b Batcher, group []job) (int, error) {
	texts := make([]string, len(group))
	for i, j := range group {
		texts[i] = j.text
	}
	var clips [][]byte
	what := fmt.Sprintf("%d lines from %q", len(texts), short(texts[0], 40))
	err := withRetry(ctx, b, what, func() (err error) {
		clips, err = b.SynthBatch(ctx, texts)
		return err
	})
	if err != nil {
		return 0, err
	}
	for i, c := range clips {
		// Too short for speech: the cut went wrong, so this line goes alone.
		if len(c) < minAudio {
			return i, nil
		}
		if err := writeClip(group[i].path, c); err != nil {
			return i, err
		}
	}
	return len(clips), nil
}

func synthOne(ctx context.Context, b Backend, text, path string) error {
	var data []byte
	err := withRetry(ctx, b, strconv.Quote(short(text, 40)), func() (err error) {
		data, err = b.Synth(ctx, text)
		if err == nil && len(data) < minAudio {
			err = errors.New("empty audio")
		}
		return err
	})
	if err != nil {
		return err
	}
	return writeClip(path, data)
}

// writeClip writes then renames, so a crash never leaves a truncated clip
// that a later run would take as cached.
func writeClip(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.part")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// withRetry calls try until it succeeds, up to attempts times with growing
// pauses; what names the work in the final error.
func withRetry(ctx context.Context, b Backend, what string, try func() error) error {
	delay := retryDelay
	for attempt := 1; ; attempt++ {
		err := try()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if attempt == attempts {
			return fmt.Errorf("%s failed on %s: %w", b.Name(), what, err)
		}
		// The engine's Retry-After wins over the backoff when it asks for longer.
		wait := delay
		var ra *retryAfterError
		if errors.As(err, &ra) {
			wait = max(wait, min(ra.after, maxRetryAfter))
		}
		slog.Debug("tts attempt failed, retrying", "backend", b.Name(), "attempt", attempt, "err", err, "delay", wait)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		delay *= 2
	}
}

func short(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

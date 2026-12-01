package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func init() { retryDelay = time.Millisecond }

var wav = bytes.Repeat([]byte{1}, 200)

func TestNewPicksBackend(t *testing.T) {
	for _, name := range []string{"http", "azure", "edge"} {
		b, err := New(Settings{Backend: name})
		if err != nil || b.Name() != name {
			t.Fatalf("New(%q) = %v, %v", name, b, err)
		}
	}
	if _, err := New(Settings{Backend: "espeak"}); err == nil {
		t.Fatal("unknown backend accepted")
	}
}

func TestHTTPBackend(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/v1/audio/speech":
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&got)
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	b, _ := New(Settings{Backend: "http", URL: srv.URL + "/", Model: "m", Voice: "v", Rate: 1.1, TimeoutSec: 5})
	if !b.Available(context.Background()) {
		t.Fatal("not available")
	}
	if b.AppliesRate() {
		t.Fatal("http should leave the rate to the caller")
	}
	data, err := b.Synth(context.Background(), "Cześć")
	if err != nil || !bytes.Equal(data, wav) {
		t.Fatalf("synth: %v", err)
	}
	want := map[string]any{"model": "m", "voice": "v", "input": "Cześć", "response_format": "wav"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if speed, ok := got["speed"]; ok {
		t.Errorf("speed %v sent, but the caller applies the rate", speed)
	}

	down, _ := New(Settings{Backend: "http", URL: "http://127.0.0.1:1"})
	if down.Available(context.Background()) {
		t.Fatal("closed port reported available")
	}
}

// TTS_API_KEY goes out as a bearer token, and changing it keeps the clip cache.
func TestHTTPBackendSendsAPIKey(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wav)
	}))
	defer srv.Close()
	keyed, _ := New(Settings{Backend: "http", URL: srv.URL, Voice: "v", APIKey: "s3"})
	if !keyed.Available(context.Background()) {
		t.Fatal("not available")
	}
	if _, err := keyed.Synth(context.Background(), "Tak."); err != nil {
		t.Fatal(err)
	}
	plain, _ := New(Settings{Backend: "http", URL: srv.URL, Voice: "v"})
	if _, err := plain.Synth(context.Background(), "Tak."); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(auth, []string{"Bearer s3", "Bearer s3", ""}) {
		t.Errorf("Authorization headers = %q", auth)
	}
	if keyed.Identity() != plain.Identity() {
		t.Error("the key is part of the clip's identity")
	}
}

func TestHTTPBackendErrorCarriesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "model not loaded", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	b, _ := New(Settings{Backend: "http", URL: srv.URL})
	_, err := b.Synth(context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "model not loaded") {
		t.Fatalf("err = %v", err)
	}
}

func TestHTTPBackendRejectsNonAudioReply(t *testing.T) {
	for ct, reject := range map[string]bool{
		"audio/wav":                false,
		"audio/mpeg":               false,
		"application/octet-stream": false,
		"text/html; charset=utf-8": true,
		"application/json":         true,
		"":                         true,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header()["Content-Type"] = []string{ct}
			_, _ = w.Write(wav)
		}))
		b, _ := New(Settings{Backend: "http", URL: srv.URL})
		_, err := b.Synth(context.Background(), "x")
		srv.Close()
		if (err != nil) != reject {
			t.Errorf("Content-Type %q: err = %v", ct, err)
		}
	}
}

func TestAzureRetryAfter(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(code)
		}))
		b := newAzure(Settings{AzureRegion: "r", AzureKey: "k"})
		b.endpoint = srv.URL
		_, err := b.Synth(context.Background(), "x")
		srv.Close()
		var ra *retryAfterError
		if !errors.As(err, &ra) || ra.after != 7*time.Second {
			t.Errorf("HTTP %d: err = %v, want a 7s Retry-After", code, err)
		}
	}
}

// waitFirst asks for a pause once, then succeeds.
type waitFirst struct {
	fake
	after time.Duration
	asked atomic.Bool
}

func (w *waitFirst) Synth(ctx context.Context, text string) ([]byte, error) {
	if !w.asked.Swap(true) {
		return nil, &retryAfterError{errors.New("rate limited"), w.after}
	}
	return wav, nil
}

func TestRetryHonoursRetryAfter(t *testing.T) {
	b := &waitFirst{after: 50 * time.Millisecond}
	start := time.Now()
	if err := synthOne(context.Background(), b, "x", filepath.Join(t.TempDir(), "x.wav")); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < b.after {
		t.Fatalf("retried after %v, the engine asked for %v", took, b.after)
	}
}

func TestAzureBackend(t *testing.T) {
	var calls atomic.Int32
	var body, key, format, ctype string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The first call is throttled, as Azure's free tier does under load.
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		key = r.Header.Get("Ocp-Apim-Subscription-Key")
		format = r.Header.Get("X-Microsoft-OutputFormat")
		ctype = r.Header.Get("Content-Type")
		_, _ = w.Write(wav)
	}))
	defer srv.Close()

	b := newAzure(Settings{Voice: "pl-PL-MarekNeural", Rate: 1.15, AzureRegion: "westeurope", AzureKey: "k"})
	if b.endpoint != "https://westeurope.tts.speech.microsoft.com/cognitiveservices/v1" {
		t.Fatalf("endpoint %s", b.endpoint)
	}
	b.endpoint = srv.URL
	if !b.Available(context.Background()) {
		t.Fatal("not available with region and key")
	}
	paths, err := SynthTo(context.Background(), b, []string{"Tom & Jerry <3"}, t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("%d calls, want a retry after 429", calls.Load())
	}
	if filepath.Ext(paths[0]) != ".wav" {
		t.Fatalf("path %s", paths[0])
	}
	wantSSML := "<speak version='1.0' xml:lang='pl-PL'><voice name='pl-PL-MarekNeural'>" +
		"<prosody rate='+15%'>Tom &amp; Jerry &lt;3</prosody></voice></speak>"
	if body != wantSSML {
		t.Errorf("ssml %q", body)
	}
	if key == "" || format != "riff-24khz-16bit-mono-pcm" || ctype != "application/ssml+xml" {
		t.Errorf("headers: key set %v, format %q, type %q", key != "", format, ctype)
	}
	if newAzure(Settings{}).Available(context.Background()) {
		t.Fatal("available without credentials")
	}
}

func TestIdentityHasRateOnlyWhereEngineAppliesIt(t *testing.T) {
	id := func(backend string, rate float64) string {
		b, err := New(Settings{Backend: backend, URL: "http://gpu:8095", Model: "m", Voice: "v", Rate: rate})
		if err != nil {
			t.Fatal(err)
		}
		return b.Identity()
	}
	if a, b := id("http", 1), id("http", 1.3); a != b || a != "http|http://gpu:8095|m|v" {
		t.Errorf("http identity %q at 1.0, %q at 1.3; a new rate must keep the cache", a, b)
	}
	// Another server is another engine, even with the same voice name.
	other, err := New(Settings{Backend: "http", URL: "http://gpu:8096", Model: "m", Voice: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if other.Identity() == id("http", 1) {
		t.Error("two http servers share one cache key")
	}
	// Existing azure and edge caches keep their names.
	for _, name := range []string{"azure", "edge"} {
		if got, want := id(name, 1.1), name+"|m|v|1.10"; got != want {
			t.Errorf("%s identity %q, want %q", name, got, want)
		}
		if id(name, 1) == id(name, 1.1) {
			t.Errorf("%s identity ignores the rate it applies", name)
		}
	}
}

// fake records calls and fails the first `fail` of them for each text.
type fake struct {
	mu      sync.Mutex
	calls   map[string]int
	fail    int
	running atomic.Int32
	peak    atomic.Int32
}

func (f *fake) Name() string                   { return "fake" }
func (f *fake) Ext() string                    { return "wav" }
func (f *fake) AppliesRate() bool              { return true }
func (f *fake) Available(context.Context) bool { return true }
func (f *fake) Identity() string               { return "fake|m|v|1.00" }
func (f *fake) Synth(ctx context.Context, text string) ([]byte, error) {
	n := f.running.Add(1)
	defer f.running.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	time.Sleep(5 * time.Millisecond)
	f.mu.Lock()
	f.calls[text]++
	c := f.calls[text]
	f.mu.Unlock()
	if c <= f.fail {
		return nil, errors.New("flaky")
	}
	if text == "empty" {
		return []byte("x"), nil
	}
	return append([]byte(text), wav...), nil
}

func TestSynthToCachesAndRunsConcurrently(t *testing.T) {
	dir := t.TempDir()
	f := &fake{calls: map[string]int{}, fail: 1}
	texts := []string{"a", "b", "c", "d", "a"}
	paths, err := SynthTo(context.Background(), f, texts, dir, 3)
	if err != nil {
		t.Fatal(err)
	}
	if paths[0] != paths[4] || paths[0] == paths[1] {
		t.Fatalf("paths %v", paths)
	}
	// sha1 of "identity|text", the name the Python version gave the same clip.
	if filepath.Base(paths[0]) != "2eb179636d8344f7ee26393601b6352d991cb20e.wav" {
		t.Fatalf("cache name %s", filepath.Base(paths[0]))
	}
	for i, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil || !bytes.HasPrefix(data, []byte(texts[i])) {
			t.Fatalf("clip %d: %v", i, err)
		}
	}
	if f.calls["a"] != 2 {
		t.Fatalf("a synthesized %d times, want one failure and one success", f.calls["a"])
	}
	if f.peak.Load() < 2 || f.peak.Load() > 3 {
		t.Fatalf("peak concurrency %d", f.peak.Load())
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*.part"))
	if len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}

	// A second run finds everything cached.
	again := &fake{calls: map[string]int{}}
	if _, err := SynthTo(context.Background(), again, texts, dir, 3); err != nil {
		t.Fatal(err)
	}
	if len(again.calls) != 0 {
		t.Fatalf("cached clips synthesized again: %v", again.calls)
	}
}

func TestSynthToRefreshesCachedClipMtime(t *testing.T) {
	dir := t.TempDir()
	paths, err := SynthTo(context.Background(), &fake{calls: map[string]int{}}, []string{"a"}, dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(paths[0], old, old); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Second)
	again := &fake{calls: map[string]int{}}
	if _, err := SynthTo(context.Background(), again, []string{"a"}, dir, 1); err != nil {
		t.Fatal(err)
	}
	if len(again.calls) != 0 {
		t.Fatalf("cached clip synthesized again: %v", again.calls)
	}
	fi, err := os.Stat(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if fi.ModTime().Before(start) {
		t.Fatalf("cache hit left mtime at %v; the runner would prune a clip in use", fi.ModTime())
	}
}

func TestSynthToGivesUpAfterRetries(t *testing.T) {
	f := &fake{calls: map[string]int{}, fail: attempts}
	_, err := SynthTo(context.Background(), f, []string{"Długa linia dialogu"}, t.TempDir(), 2)
	if err == nil || !strings.Contains(err.Error(), "fake failed on") || !strings.Contains(err.Error(), "flaky") {
		t.Fatalf("err = %v", err)
	}
	if f.calls["Długa linia dialogu"] != attempts {
		t.Fatalf("%d attempts", f.calls["Długa linia dialogu"])
	}
}

func TestSynthToRejectsEmptyAudio(t *testing.T) {
	f := &fake{calls: map[string]int{}}
	_, err := SynthTo(context.Background(), f, []string{"empty"}, t.TempDir(), 1)
	if err == nil || !strings.Contains(err.Error(), "empty audio") {
		t.Fatalf("err = %v", err)
	}
}

// batcher reads texts in batches, stopping before "alone".
type batcher struct {
	fake
	batches [][]string
}

func (b *batcher) BatchBytes() int { return 1000 }
func (b *batcher) SynthBatch(ctx context.Context, texts []string) ([][]byte, error) {
	b.mu.Lock()
	b.batches = append(b.batches, texts)
	b.mu.Unlock()
	var clips [][]byte
	for _, t := range texts {
		if t == "alone" {
			break
		}
		clips = append(clips, append([]byte("batch "+t), wav...))
	}
	return clips, nil
}

func TestSynthToBatches(t *testing.T) {
	dir := t.TempDir()
	b := &batcher{fake: fake{calls: map[string]int{}}}
	texts := []string{"a", "b", "c", "alone", "d", "e"}
	paths, err := SynthTo(context.Background(), b, texts, dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		want := "batch " + texts[i]
		if texts[i] == "alone" {
			want = "alone"
		}
		if !bytes.HasPrefix(data, []byte(want)) {
			t.Errorf("clip %d starts %q, want %q", i, data[:len(want)], want)
		}
	}
	// a b c (stops before alone) | alone read alone | d e
	if len(b.batches) != 2 || len(b.calls) != 1 || b.calls["alone"] != 1 {
		t.Fatalf("batches %v, single calls %v", b.batches, b.calls)
	}
}

func TestBatchesSplitByLinesAndBytes(t *testing.T) {
	todo := []job{{text: "aaaa"}, {text: "bb"}, {text: "c"}, {text: "dddddd"}}
	var got []int
	for _, g := range batches(todo, 3, 8) {
		got = append(got, len(g))
	}
	if len(got) != 3 || got[0] != 2 || got[1] != 1 || got[2] != 1 {
		t.Fatalf("group sizes %v, want [2 1 1]", got)
	}
	if n := len(batches(todo, 1, 1<<30)); n != 4 {
		t.Fatalf("%d single groups", n)
	}
}

func TestLimitSharesSlotsAndKeepsBatching(t *testing.T) {
	f := &fake{calls: map[string]int{}}
	l := Limit(f, 1)
	if _, ok := l.(Batcher); ok {
		t.Fatal("a backend without batches became a Batcher")
	}
	var wg sync.WaitGroup
	for _, text := range []string{"a", "b", "c", "d"} {
		wg.Go(func() { _, _ = l.Synth(context.Background(), text) })
	}
	wg.Wait()
	if f.peak.Load() != 1 {
		t.Fatalf("%d requests at once through one slot", f.peak.Load())
	}
	if l.Identity() != f.Identity() {
		t.Fatal("the limit changed the cache identity")
	}
	b := &batcher{fake: fake{calls: map[string]int{}}}
	lb, ok := Limit(b, 2).(Batcher)
	if !ok || lb.BatchBytes() != b.BatchBytes() {
		t.Fatal("a batching backend lost its batches behind the limit")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	full := Limit(f, 1).(*limited)
	full.slots <- struct{}{}
	if _, err := full.Synth(ctx, "x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting for a slot ignored the context: %v", err)
	}
}

func TestReleaseDeletesOnlyClipsNoOneHolds(t *testing.T) {
	dir := t.TempDir()
	f := &fake{calls: map[string]int{}}
	a, err := SynthTo(context.Background(), f, []string{"Tak.", "Nie."}, dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := SynthTo(context.Background(), f, []string{"Tak."}, dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	Release(a, true) // the first video is done; the second still decodes "Tak."
	if _, err := os.Stat(b[0]); err != nil {
		t.Fatal("a clip another video holds was deleted")
	}
	if _, err := os.Stat(a[1]); !os.IsNotExist(err) {
		t.Fatal("a clip nobody holds was kept")
	}
	Release(b, false) // the second failed: its clips stay for the rerun
	if _, err := os.Stat(b[0]); err != nil {
		t.Fatal("a failed video's clip was deleted")
	}
	holds.Lock()
	defer holds.Unlock()
	for p, n := range holds.n {
		if strings.HasPrefix(p, dir) {
			t.Fatalf("hold left behind on %s: %d", p, n)
		}
	}
}

// An unreadable clip goes only once no video holds it, however many times
// its own video used the line.
func TestRemoveUnheldWaitsForEveryHolder(t *testing.T) {
	dir := t.TempDir()
	f := &fake{calls: map[string]int{}}
	a, err := SynthTo(context.Background(), f, []string{"Tak.", "Tak."}, dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := SynthTo(context.Background(), f, []string{"Tak."}, dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	Release(a, false)
	RemoveUnheld(a[0])
	if _, err := os.Stat(a[0]); err != nil {
		t.Fatal("a clip another video holds was deleted")
	}
	Release(b, false)
	RemoveUnheld(b[0])
	if _, err := os.Stat(b[0]); !os.IsNotExist(err) {
		t.Fatal("an unreadable clip no one holds was kept")
	}
	RemoveUnheld("") // nothing to delete
}

// never cuts any reply, as if the service stopped sending its marks.
type never struct {
	fake
	batches atomic.Int32
}

func (n *never) BatchBytes() int { return 1000 }
func (n *never) SynthBatch(context.Context, []string) ([][]byte, error) {
	n.batches.Add(1)
	return nil, nil
}

func TestBatchesThatNeverCutStopEarly(t *testing.T) {
	n := &never{fake: fake{calls: map[string]int{}}}
	texts := make([]string, 30)
	for i := range texts {
		texts[i] = strings.Repeat("x", i+1)
	}
	if _, err := SynthTo(context.Background(), n, texts, t.TempDir(), 1); err != nil {
		t.Fatal(err)
	}
	if got := n.batches.Load(); got != maxMisses {
		t.Fatalf("%d batches, want batching to stop after %d", got, maxMisses)
	}
	if len(n.calls) != len(texts) {
		t.Fatalf("%d lines read alone, want all %d", len(n.calls), len(texts))
	}
}

func TestAzureLocaleFollowsTheVoice(t *testing.T) {
	for voice, want := range map[string]string{
		"pl-PL-MarekNeural":  "pl-PL",
		"ru-RU-DmitryNeural": "ru-RU",
		"marek":              "en-US",
	} {
		if got := locale(voice); got != want {
			t.Errorf("locale(%q) = %q, want %q", voice, got, want)
		}
	}
}

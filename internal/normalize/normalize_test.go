package normalize

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestRules(t *testing.T) {
	cases := []struct{ raw, spoken string }{
		{"na 60%", "na 60 procent"},
		{"Dał mi 100$", "Dał mi 100 dolarów"},
		{"Dał mi $100 za to.", "Dał mi 100 dolarów za to."},
		{"Bilet za \u20ac20 i 5\u20ac.", "Bilet za 20 euro i 5 euro."},
		{"2,000 ludzi", "2000 ludzi"},
		{"50 000 dolarów", "50000 dolarów"},
		{"50\u00a0000 zł", "50000 zł"},
		{"1,234,56", "1234,56"},
		// The grouping backs off to the last group that ends a number.
		{"1 000 0000", "1000 0000"},
		{"12,5 mln", "12,5 mln"},
		{"To dr House.", "To doktor House."},
		{"dr. Kowalski i mgr Nowak", "doktor Kowalski i magister Nowak"},
		{"prof. Nowak, np. tak, itd.", "profesor Nowak, na przykład tak, i tak dalej"},
		// Word boundaries know Polish letters: no "doktor" inside these.
		{"Wędrówka i drób.", "Wędrówka i drób."},
		{"OK.", "okej."},
		{"ok, wiem", "okej, wiem"},
		{"Było ok. 50 osób", "Było około 50 osób"},
		{"No dobra, ok.", "No dobra, okej."},
		{"ok ludzi", "ok ludzi"},
		{"W L.A. i USA.", "W Los Angeles i u es a."},
		{"Ma 190 cm", "Ma 190 centymetrów"},
		{"12km i 5 kg", "12 kilometrów i 5 kilogramów"},
		{"Ma 5 cmentarzy", "Ma 5 cmentarzy"},
		{"Ringling Bros. & Barnum", "Ringling Bros. i Barnum"},
		{"Kto?\u00a0 Ja. ", "Kto? Ja."},
		{"Zwykłe zdanie.", "Zwykłe zdanie."},
	}
	for _, c := range cases {
		if got := Rules(c.raw, "pl"); got != c.spoken {
			t.Errorf("Rules(%q) = %q, want %q", c.raw, got, c.spoken)
		}
	}
}

type request struct {
	Model       string    `json:"model"`
	Temperature float64   `json:"temperature"`
	Messages    []message `json:"messages"`
}

// fake serves /v1/chat/completions; answer gets the cues sent and returns the
// reply content and the HTTP status.
type fake struct {
	llm   *LLM
	calls atomic.Int32

	mu   sync.Mutex
	auth string           // Authorization header of the last request
	sent []map[string]any // cues of the last request
}

func (f *fake) last() (string, []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.auth, f.sent
}

func fakeLLM(t *testing.T, answer func(items []map[string]any) (string, int)) *fake {
	t.Helper()
	f := &fake{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.Model != "m" || req.Temperature != 0.2 || len(req.Messages) != 2 ||
			req.Messages[0].Role != "system" || req.Messages[0].Content != systemPrompt {
			t.Errorf("unexpected request %+v", req)
			return
		}
		var items []map[string]any
		if err := json.Unmarshal([]byte(req.Messages[1].Content), &items); err != nil {
			t.Error(err)
			return
		}
		f.mu.Lock()
		f.auth, f.sent = r.Header.Get("Authorization"), items
		f.mu.Unlock()
		content, status := answer(items)
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		reply := map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}}}}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(srv.Close)
	f.llm = &LLM{URL: srv.URL + "/v1", Model: "m"}
	return f
}

func listOf(items []map[string]any, text func(i int) string) string {
	answer := make([]map[string]any, len(items))
	for n, o := range items {
		i := int(o["i"].(float64))
		answer[n] = map[string]any{"i": i, "t": text(i)}
	}
	out, _ := json.Marshal(answer)
	return string(out)
}

func TestRewriteUsesTheAnswer(t *testing.T) {
	f := fakeLLM(t, func(items []map[string]any) (string, int) {
		return "```json\n" + listOf(items, func(int) string { return "Nie mam dwunastu lat." }) + "\n```", 200
	})
	got := f.llm.Rewrite(context.Background(), []string{"Nie mam 12 lat."}, []int{0})
	if want := []string{"Nie mam dwunastu lat."}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if auth, _ := f.last(); auth != "" {
		t.Errorf("Authorization = %q without a key", auth)
	}
}

func TestRewriteAppliesRulesToTheAnswer(t *testing.T) {
	f := fakeLLM(t, func(items []map[string]any) (string, int) {
		return `[{"i": "0", "t": "To dr House."}]`, 200
	})
	got := f.llm.Rewrite(context.Background(), []string{"To dr House."}, nil)
	if want := []string{"To doktor House."}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRewriteSendsLimitsAndKey(t *testing.T) {
	f := fakeLLM(t, func(items []map[string]any) (string, int) {
		return listOf(items, func(i int) string { return fmt.Sprint(i) }), 200
	})
	f.llm.URL += "/"
	f.llm.Key = "test-key"
	got := f.llm.Rewrite(context.Background(), []string{"a", "b <i>&"}, []int{0, 40})
	if want := []string{"0", "1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	want := []map[string]any{{"i": 0.0, "t": "a", "max": nil}, {"i": 1.0, "t": "b <i>&", "max": 40.0}}
	auth, sent := f.last()
	if !reflect.DeepEqual(sent, want) {
		t.Errorf("sent %v, want %v", sent, want)
	}
	if auth != "Bearer test-key" {
		t.Errorf("Authorization = %q", auth)
	}
}

func TestRewriteKeepsTextWhenTheAnswerIsIncomplete(t *testing.T) {
	f := fakeLLM(t, func(items []map[string]any) (string, int) {
		return `[{"i": 0, "t": "a"}]`, 200
	})
	got := f.llm.Rewrite(context.Background(), []string{"raz", "dwa"}, []int{0, 0})
	if want := []string{"raz", "dwa"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRewriteKeepsTextOnABadAnswer(t *testing.T) {
	for _, content := range []string{
		"Nie wiem.",
		`[{"i": 0, "t": "a"}, {"i": 5, "t": "b"}]`,
		`[{"t": "a"}, {"i": 1, "t": "b"}]`,
		`[{"i": 0.5, "t": "a"}, {"i": 1, "t": "b"}]`,
		`["a", "b"]`,
		`[{"i": 0, "t": "a"`,
	} {
		f := fakeLLM(t, func([]map[string]any) (string, int) { return content, 200 })
		got := f.llm.Rewrite(context.Background(), []string{"raz", "dwa"}, nil)
		if want := []string{"raz", "dwa"}; !reflect.DeepEqual(got, want) {
			t.Errorf("answer %q: got %q, want %q", content, got, want)
		}
	}
}

func TestRewriteSurvivesAServerError(t *testing.T) {
	f := fakeLLM(t, func([]map[string]any) (string, int) { return "", http.StatusServiceUnavailable })
	got := f.llm.Rewrite(context.Background(), []string{"raz"}, []int{0})
	if want := []string{"raz"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRewriteBatches(t *testing.T) {
	// The second batch (cues 2 and 3) fails; the others are rewritten.
	f := fakeLLM(t, func(items []map[string]any) (string, int) {
		if items[0]["i"].(float64) == 2 {
			return "", http.StatusInternalServerError
		}
		return listOf(items, func(i int) string { return fmt.Sprintf("nowe %d", i) }), 200
	})
	f.llm.Batch = 2
	got := f.llm.Rewrite(context.Background(), []string{"a", "b", "c", "d", "e"}, nil)
	if want := []string{"nowe 0", "nowe 1", "c", "d", "nowe 4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if f.calls.Load() != 3 {
		t.Errorf("%d requests, want 3", f.calls.Load())
	}
}

func TestRewriteStopsWhenCanceled(t *testing.T) {
	f := fakeLLM(t, func(items []map[string]any) (string, int) {
		return listOf(items, func(int) string { return "nowe" }), 200
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := f.llm.Rewrite(ctx, []string{"a", "b"}, nil)
	if want := []string{"a", "b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if f.calls.Load() != 0 {
		t.Errorf("%d requests after cancel", f.calls.Load())
	}
}

func TestRewriteStopsAtAnUnreachableServer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens there any more: connection refused
	var calls atomic.Int32
	l := &LLM{URL: url, Model: "m", Batch: 1}
	orig := client.Transport
	client.Transport = roundTripCounter{&calls, http.DefaultTransport}
	defer func() { client.Transport = orig }()
	got := l.Rewrite(context.Background(), []string{"raz", "dwa", "trzy"}, nil)
	if !slices.Equal(got, []string{"raz", "dwa", "trzy"}) {
		t.Fatalf("Rewrite = %v", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("%d requests to a dead server, want 1", calls.Load())
	}
}

type roundTripCounter struct {
	n    *atomic.Int32
	next http.RoundTripper
}

func (r roundTripCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	r.n.Add(1)
	return r.next.RoundTrip(req)
}

// TestOtherLanguages: the Polish words stay out of other languages, which get
// the digit grouping and an English prompt naming the language.
func TestOtherLanguages(t *testing.T) {
	if got := Rules("dr. Smith, 50 000 $ i 5 %", "ru"); got != "dr. Smith, 50000 $ i 5 %" {
		t.Errorf("Rules ru = %q", got)
	}
	if got := Rules("5 %", ""); got != "5 procent" {
		t.Errorf("Rules default = %q", got)
	}
	if p := prompt("uk"); !strings.Contains(p, "Ukrainian film voice-over") || strings.Contains(p, "%!") {
		t.Errorf("prompt uk = %q", p)
	}
	if prompt("") != systemPrompt || prompt("pl") != systemPrompt {
		t.Error("Polish lost its prompt")
	}
}

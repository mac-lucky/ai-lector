package schedule

import (
	"strings"
	"testing"

	"github.com/mac-lucky/ai-lector/internal/subs"
)

func TestLineStartsAfterTheActor(t *testing.T) {
	p := Place([]subs.Cue{{Start: 10, End: 12, Text: "a"}}, []float64{1}, 0.35, 1.15)
	if p[0].Start != 10.35 || p[0].Tempo != 1 {
		t.Fatalf("got %+v", p[0])
	}
}

func TestLongLineIsSpedUpButNotBeyondMaxTempo(t *testing.T) {
	cues := []subs.Cue{{Start: 0, End: 2, Text: "a"}, {Start: 2, End: 4, Text: "b"}}
	p := Place(cues, []float64{2.1, 1.0}, 0.3, 1.15)
	if !(p[0].Tempo > 1 && p[0].Tempo <= 1.15) {
		t.Fatalf("tempo %v", p[0].Tempo)
	}
}

func TestLinesNeverOverlap(t *testing.T) {
	var cues []subs.Cue
	for _, s := range []float64{0, 1, 2, 3} {
		cues = append(cues, subs.Cue{Start: s, End: s + 1, Text: "x"})
	}
	p := Place(cues, []float64{2.5, 2.5, 2.5, 2.5}, 0.3, 1.15)
	for i := 1; i < len(p); i++ {
		if p[i].Start < p[i-1].Start+p[i-1].Length+minGap-1e-9 {
			t.Fatalf("line %d overlaps: %+v after %+v", i, p[i], p[i-1])
		}
	}
	if p[len(p)-1].Late <= 0 {
		t.Fatal("last line should run late")
	}
}

func TestCharLimitsOnlyForLinesThatCannotFit(t *testing.T) {
	cues := []subs.Cue{{Start: 0, End: 1}, {Start: 1.2, End: 5}}
	limits := CharLimits(cues, []string{strings.Repeat("x", 60), "krótko"}, 1.15)
	if limits[0] == 0 || limits[0] >= 60 {
		t.Fatalf("first limit %d", limits[0])
	}
	if limits[1] != 0 {
		t.Fatalf("second limit %d", limits[1])
	}
}

func TestCharLimitsCountCharactersNotBytes(t *testing.T) {
	// 0.3 s minimum slot: 0.3 * 14 * 1 = 4 characters, and "żółć" is 4 of them in 8 bytes.
	limits := CharLimits([]subs.Cue{{Start: 0, End: 0}}, []string{"żółć"}, 1)
	if limits[0] != 0 {
		t.Fatalf("limit %d for a text that fits", limits[0])
	}
}

func TestSlots(t *testing.T) {
	cues := []subs.Cue{{Start: 0, End: 1}, {Start: 1.1, End: 2}, {Start: 2.05, End: 3}}
	got := Slots(cues)
	want := []float64{1.1, 0.95, 2.15}
	for i := range want {
		if d := got[i] - want[i]; d > 1e-9 || d < -1e-9 {
			t.Fatalf("slots %v, want %v", got, want)
		}
	}
}

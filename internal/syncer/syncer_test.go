package syncer

import (
	"math"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/mac-lucky/ai-lector/internal/subs"
	"github.com/mac-lucky/ai-lector/internal/vad"
)

// episode makes up 25 minutes of dialogue: the speech mask a detector would
// return (with laughter and music it mistakes for speech, and words it
// misses) and subtitles that start a little before each line and linger
// after it, as real ones do. A tenth of the lines have no subtitle.
func episode(seed uint64) ([]subs.Cue, []bool) {
	rng := rand.New(rand.NewPCG(seed, 7))
	const n = 25 * 60 * vad.Hz
	mask := make([]bool, n)
	var cues []subs.Cue
	t := 2.0
	for {
		gap := rng.ExpFloat64() * 1.5
		if rng.Float64() < 0.08 {
			gap += 10 + rng.Float64()*30 // a scene without dialogue
		}
		start := t + 0.2 + gap
		end := start + 0.8 + rng.Float64()*3.2
		if end > float64(n)/vad.Hz-5 {
			break
		}
		for f := int(start * vad.Hz); f < int(end*vad.Hz); f++ {
			mask[f] = true
		}
		if rng.Float64() < 0.3 { // a breath inside the line
			p := start + rng.Float64()*(end-start)
			for f := int(p * vad.Hz); f < int((p+0.3)*vad.Hz) && f < n; f++ {
				mask[f] = false
			}
		}
		if rng.Float64() < 0.9 {
			cues = append(cues, subs.Cue{
				Start: start - rng.Float64()*0.3,
				End:   end + 0.2 + rng.Float64()*0.6,
				Text:  strconv.Itoa(len(cues)),
			})
		}
		t = end
	}
	// Laughter and music: a tenth of the time, anywhere.
	for range 300 {
		a := rng.IntN(n)
		for f := a; f < min(n, a+50+rng.IntN(250)); f++ {
			mask[f] = true
		}
	}
	// Missed words.
	for range 400 {
		a := rng.IntN(n)
		for f := a; f < min(n, a+10+rng.IntN(30)); f++ {
			mask[f] = false
		}
	}
	return cues, mask
}

func transform(cues []subs.Cue, f func(float64) float64) []subs.Cue {
	out := make([]subs.Cue, 0, len(cues))
	for _, c := range cues {
		out = append(out, subs.Cue{Start: f(c.Start), End: f(c.End), Text: c.Text})
	}
	return out
}

// medianError is the median distance between aligned cue starts and the
// originals, matched by text.
func medianError(t *testing.T, aligned, orig []subs.Cue) float64 {
	t.Helper()
	var d []float64
	for _, c := range aligned {
		i, err := strconv.Atoi(c.Text)
		if err != nil {
			t.Fatalf("cue text %q", c.Text)
		}
		d = append(d, math.Abs(c.Start-orig[i].Start))
	}
	return median(d)
}

const testMin = 1.5

func TestAlignRecovers(t *testing.T) {
	cues, mask := episode(1)
	cutAt := cues[len(cues)/2].Start
	cases := []struct {
		name   string
		cues   []subs.Cue
		scale  float64
		pieces int
	}{
		{"in sync", cues, 1, 1},
		{"3.7 s late", transform(cues, func(x float64) float64 { return x + 3.7 }), 1, 1},
		{"42 s early", transform(cues, func(x float64) float64 { return x - 42 }), 1, 1},
		{"made for 23.976 fps", transform(cues, func(x float64) float64 { return x * 25 / 23.976 }), 23.976 / 25, 1},
		{"made for 25 fps, plus 2 s", transform(cues, func(x float64) float64 { return x*23.976/25 + 2 }), 25 / 23.976, 1},
		// The subtitle's release lacks a 15 s scene the video has.
		{"15 s scene missing", transform(cues, func(x float64) float64 {
			if x >= cutAt {
				return x - 15
			}
			return x
		}), 1, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			aligned, r := Align(c.cues, mask)
			t.Logf("%+v", r)
			if !Acceptable(r, testMin) {
				t.Errorf("not acceptable: score %.2f, agreement %.2f", r.Score, r.Agreement)
			}
			if math.Abs(r.Scale-c.scale) > 1e-6 {
				t.Errorf("scale %.5f, want %.5f", r.Scale, c.scale)
			}
			if r.Pieces != c.pieces {
				t.Errorf("%d pieces, want %d", r.Pieces, c.pieces)
			}
			if e := medianError(t, aligned, cues); e > 0.15 {
				t.Errorf("median timing error %.2f s", e)
			}
			if len(aligned) < len(cues)-3 {
				t.Errorf("%d of %d cues left", len(aligned), len(cues))
			}
		})
	}
}

func TestAlignRejectsOtherEpisode(t *testing.T) {
	_, mask := episode(1)
	for seed := uint64(2); seed < 6; seed++ {
		other, _ := episode(seed)
		_, r := Align(other, mask)
		if Acceptable(r, testMin) || r.Score > 1 {
			t.Errorf("seed %d: accepted another episode's subtitle: %+v", seed, r)
		}
	}
}

func TestAlignRejectsHalfOff(t *testing.T) {
	// A second half 9 s off and nothing in between to anchor a piece is
	// still told apart: whatever piece the search settles on, the windows of
	// the other half do not agree with it.
	cues, mask := episode(3)
	mid := cues[len(cues)/2].Start
	_, r := Align(transform(cues, func(x float64) float64 {
		if x >= mid {
			return x + 9 + (x-mid)*0.01 // drifting too fast for any piece to hold
		}
		return x
	}), mask)
	if Acceptable(r, testMin) {
		t.Errorf("accepted: %+v", r)
	}
}

func TestMeasure(t *testing.T) {
	cues, mask := episode(4)
	synced := Measure(cues, mask)
	late := Measure(transform(cues, func(x float64) float64 { return x + 1 }), mask)
	other, _ := episode(9)
	wrong := Measure(other, mask)
	t.Logf("synced %.2f, 1 s late %.2f, other episode %.2f", synced, late, wrong)
	if synced < 3 || late > synced/2 || wrong > 1 {
		t.Errorf("synced %.2f, 1 s late %.2f, other episode %.2f", synced, late, wrong)
	}
}

func TestAlignEdgeCases(t *testing.T) {
	_, mask := episode(5)
	if out, r := Align(nil, mask); len(out) != 0 || Acceptable(r, testMin) {
		t.Errorf("no cues: %v %+v", out, r)
	}
	one := []subs.Cue{{Start: 10, End: 12, Text: "x"}}
	if out, r := Align(one, nil); len(out) != 1 || Acceptable(r, testMin) {
		t.Errorf("no audio: %v %+v", out, r)
	}
	if _, r := Align(one, mask); Acceptable(r, testMin) {
		t.Errorf("one cue proves nothing: %+v", r)
	}
	cues, _ := episode(5)
	if out, r := Align(cues, make([]bool, len(mask))); Acceptable(r, testMin) || out[0] != cues[0] {
		t.Errorf("silent audio: %+v", r)
	}
	// A subtitle made for a release with 50 s more at the start: its lines
	// for that intro land before the video starts and are dropped.
	cues, mask = episode(6)
	late := append([]subs.Cue{{Start: 3, End: 5, Text: "intro"}, {Start: 20, End: 23, Text: "intro"}},
		transform(cues, func(x float64) float64 { return x + 50 })...)
	aligned, r := Align(late, mask)
	for _, c := range aligned {
		if c.Start < 0 || c.End <= c.Start || c.Text == "intro" {
			t.Fatalf("cue %q at %.2f-%.2f", c.Text, c.Start, c.End)
		}
	}
	if !Acceptable(r, testMin) || r.Dropped != 2 {
		t.Errorf("%+v", r)
	}
}

func TestAlignTo(t *testing.T) {
	cues, mask := episode(7)
	// The English subtitle of the same release: the same lines, timed by
	// someone else, a few merged or missing.
	rng := rand.New(rand.NewPCG(7, 8))
	var ref []subs.Cue
	for i := 0; i < len(cues); i++ {
		c := cues[i]
		if rng.Float64() < 0.1 {
			continue
		}
		if i+1 < len(cues) && rng.Float64() < 0.1 && cues[i+1].Start-c.End < 1 {
			c.End = cues[i+1].End
			i++
		}
		c.Start += rng.Float64()*0.4 - 0.2
		c.End += rng.Float64()*0.4 - 0.2
		ref = append(ref, c)
	}
	// The Polish one, made for a cut with two ad breaks of other lengths.
	third := cues[len(cues)/3].Start
	twoThirds := cues[2*len(cues)/3].Start
	pl := transform(cues, func(x float64) float64 {
		switch {
		case x < third:
			return x + 5
		case x < twoThirds:
			return x + 2.6
		}
		return x
	})
	aligned, r := AlignTo(pl, ref, mask)
	t.Logf("%+v", r)
	if !Acceptable(r, testMin) || r.Pieces != 3 {
		t.Errorf("score %.2f, agreement %.2f, %d pieces", r.Score, r.Agreement, r.Pieces)
	}
	if e := medianError(t, aligned, cues); e > 0.15 {
		t.Errorf("median timing error %.2f s", e)
	}
	// Against another episode's audio the reference proves nothing.
	_, other := episode(8)
	if _, r := AlignTo(pl, ref, other); Acceptable(r, testMin) {
		t.Errorf("accepted on another episode's audio: %+v", r)
	}
}

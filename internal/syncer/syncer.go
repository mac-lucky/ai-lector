// Package syncer checks, and fixes where it can, that subtitles line up with
// the speech in the original audio.
//
// Every cue is a span of time that should hold speech. Shifting all spans by
// d and adding up the speech evidence under them gives a profile over d (a
// cross-correlation, computed exactly from prefix sums since cues are boxes).
// A subtitle that belongs to the audio has one clear peak in that profile; one
// for another episode or a garbled file has none. The search covers shifts up
// to a minute, the usual framerate conversions, and, like alass, a split into
// pieces with their own shifts where the subtitle was made for another cut.
//
// The score of the result is measured on cues held out of the fit (see
// heldOut), so a search over many shifts and pieces cannot make a wrong
// subtitle look aligned, and it is scaled by the share of the file whose
// few-minute windows each line up where their cues were put, so one clear
// stretch cannot carry another that is still off.
package syncer

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/mac-lucky/ai-lector/internal/subs"
	"github.com/mac-lucky/ai-lector/internal/vad"
)

// Report says how well the chosen cues line up with the speech.
type Report struct {
	// Score is how many times better the chosen alignment explains the
	// speech than the best wrong one, on held-out cues, times Agreement:
	// near 0 for another video's subtitle, 5 to 12 for a clean match.
	Score   float64
	Offset  float64 // seconds applied to the whole file (or the first segment)
	Scale   float64 // framerate correction applied, 1 when none
	Pieces  int     // segments with their own offset (1 = one global shift)
	Method  string  // how the result was obtained, for logs
	Details string  // anything else worth logging
	Dropped int     // cues left out: on top of another piece, or moved outside the audio
	// Agreement is the share of cues whose few-minute window, on its own,
	// lines up best where the cues were put (within a second).
	Agreement float64
}

// Tuning; calib_test.go measures these on real episodes.
const (
	maxShift = 60 * vad.Hz // farthest shift searched, in frames
	// Speech evidence at a frame is measured against the speech share of
	// this much audio around it, so dense dialogue and long silences weigh
	// nothing and the starts and ends of speech carry the timing.
	contextFrames = 5 * vad.Hz
	// Shifts closer than this to a peak count as the peak itself, not as a
	// competing alignment.
	peakWidth = 2 * vad.Hz
	// A non-unit framerate scale must explain this much more speech than the
	// best plain shift before it is used.
	scaleGain = 1.15
)

// Framerate conversions subtitles commonly carry over from another release.
var scales = []float64{
	1,
	25 / 23.976, 23.976 / 25,
	24 / 23.976, 23.976 / 24,
	25 / 24.0, 24 / 25.0,
}

// minAgreement is the share of the file that must line up on its own,
// whatever the score: a clear match over most of an episode must not carry
// a stretch that is still off.
const minAgreement = 0.8

// Acceptable reports whether aligned cues are good enough to voice.
func Acceptable(r Report, minimum float64) bool {
	return r.Score >= minimum && r.Agreement >= minAgreement
}

// Measure rates cues exactly as they are, without moving them, on the same
// scale as Score but without holding cues out: a list in sync scores about
// what Align's result does, the same list half a second off well under that,
// and a second off near 0.
func Measure(cues []subs.Cue, mask []bool) float64 {
	if len(cues) == 0 || len(mask) == 0 {
		return 0
	}
	ev := newEvidence(mask)
	sp := toSpans(cues, 1)
	p := ev.profile(sp, nil, -maxShift, maxShift)
	return score(p, maxShift)
}

// Align returns the cues shifted (and, where needed, rescaled or split into
// pieces with their own offsets) to best match the speech mask, with a report.
func Align(cues []subs.Cue, mask []bool) ([]subs.Cue, Report) {
	r := Report{Scale: 1, Pieces: 1}
	if len(cues) == 0 || len(mask) == 0 {
		r.Method = "nothing to align"
		return cues, r
	}
	cues = slices.Clone(cues)
	slices.SortStableFunc(cues, func(a, b subs.Cue) int { return cmp.Compare(a.Start, b.Start) })
	ev := newEvidence(mask)

	plain := toSpans(cues, 1)
	before := ev.profile(plain, nil, -maxShift, maxShift)

	// One shift for the whole file, at each framerate scale.
	scale, spans, shift, value := 1.0, plain, argmax(before)-maxShift, slices.Max(before)
	if value <= 0 {
		r.Method = "no speech under the cues at any shift"
		return cues, r
	}
	for _, s := range scales[1:] {
		sp := toSpans(cues, s)
		p := ev.profile(sp, nil, -maxShift, maxShift)
		if i := argmax(p); p[i] > value*scaleGain && p[i] > 0 {
			scale, spans, shift, value = s, sp, i-maxShift, p[i]
		}
	}

	// Pieces with their own shifts, each within a minute of the global one.
	offs := make([]int, len(spans))
	if cands := ev.candidates(spans, shift); len(cands) > 1 {
		offs = ev.assign(spans, cands, splitCost*ev.cueNoise(spans, shift))
	} else {
		for i := range offs {
			offs[i] = shift
		}
	}
	ev.settle(spans, offs, shift)
	keep := ev.resolveOverlaps(spans, offs)

	// Cues moved outside the audio belong to footage this video does not have.
	length := float64(len(mask)) / vad.Hz
	out := make([]subs.Cue, 0, len(cues))
	var keptSpans []span
	var keptOffs []int
	for i, c := range cues {
		d := float64(offs[i]) / vad.Hz
		start, end := c.Start*scale+d, c.End*scale+d
		if !keep[i] || end <= 0 || start >= length {
			r.Dropped++
			continue
		}
		out = append(out, subs.Cue{Start: max(start, 0), End: end, Text: c.Text})
		keptSpans = append(keptSpans, spans[i])
		keptOffs = append(keptOffs, offs[i])
	}
	if len(out) == 0 {
		r.Method = "no cue lands on the audio"
		return out, r
	}
	r.Agreement = ev.agreement(keptSpans, keptOffs)
	r.Score = ev.heldOutScore(keptSpans, keptOffs) * r.Agreement
	r.Scale = scale
	r.Offset = float64(keptOffs[0]) / vad.Hz
	pieces := runs(keptOffs)
	r.Pieces = len(pieces)

	switch {
	case r.Pieces > 1:
		r.Method = "pieces"
		var b []byte
		for _, p := range pieces {
			b = fmt.Appendf(b, " %.2fs@%d", float64(p.off)/vad.Hz, p.from)
		}
		r.Details = "piece shifts (shift@cue):" + string(b)
	case scale != 1:
		r.Method = "scale"
	case keptOffs[0] != 0:
		r.Method = "shift"
	default:
		r.Method = "as given"
	}
	if r.Dropped > 0 {
		r.Details = strings.TrimPrefix(fmt.Sprintf("%s; %d cues dropped (overlapping or outside the audio)", r.Details, r.Dropped), "; ")
	}
	return out, r
}

// AlignTo aligns cues to ref, another subtitle of the same video that Align
// has already placed on the audio (as Align returned it, and accepted). It is
// for when the speech is too weak to place pieces: subtitle against subtitle
// is a far cleaner signal than subtitle against speech, and it finds cut
// differences the audio alone cannot confirm. The report then scores the
// result against the audio, as Align would, so Acceptable applies as usual.
func AlignTo(cues, ref []subs.Cue, mask []bool) ([]subs.Cue, Report) {
	covered := make([]bool, len(mask))
	for _, c := range ref {
		for f := max(0, int(c.Start*vad.Hz)); f < min(len(covered), int(c.End*vad.Hz)); f++ {
			covered[f] = true
		}
	}
	out, r := Align(cues, covered)
	r.Method = "reference " + r.Method
	if len(out) == 0 || len(mask) == 0 {
		r.Score, r.Agreement = 0, 0
		return out, r
	}
	ev := newEvidence(mask)
	sp := toSpans(out, 1)
	offs := make([]int, len(sp))
	r.Agreement = ev.agreement(sp, offs)
	r.Score = ev.heldOutScore(sp, offs) * r.Agreement
	return out, r
}

// span is a cue in mask frames, end exclusive.
type span struct{ a, b int }

func toSpans(cues []subs.Cue, scale float64) []span {
	sp := make([]span, len(cues))
	for i, c := range cues {
		a := int(math.Round(c.Start * scale * vad.Hz))
		b := int(math.Round(c.End * scale * vad.Hz))
		sp[i] = span{a, max(a, b)}
	}
	return sp
}

// evidence is the prefix sum of per-frame speech evidence: 1 for speech, 0
// otherwise, minus the speech share of the surrounding contextFrames. A cue
// over speech that starts and stops where it does gains; a cue over silence,
// or one that straddles the edge of speech, loses. Frames outside the audio
// count zero.
type evidence []float64

func newEvidence(mask []bool) evidence {
	n := len(mask)
	count := make([]int, n+1)
	for i, m := range mask {
		count[i+1] = count[i]
		if m {
			count[i+1]++
		}
	}
	ev := make(evidence, n+1)
	half := contextFrames / 2
	for i, m := range mask {
		a, b := max(0, i-half), min(n, i+half+1)
		v := -float64(count[b]-count[a]) / float64(b-a)
		if m {
			v++
		}
		ev[i+1] = ev[i] + v
	}
	return ev
}

// sum is the evidence in frames [a, b).
func (e evidence) sum(a, b int) float64 {
	n := len(e) - 1
	return e[min(max(b, 0), n)] - e[min(max(a, 0), n)]
}

// profile returns, for every shift d in [lo, hi] frames, the evidence under
// all spans moved by their own offset (none when offs is nil) plus d.
func (e evidence) profile(spans []span, offs []int, lo, hi int) []float64 {
	p := make([]float64, hi-lo+1)
	for i, s := range spans {
		o := 0
		if offs != nil {
			o = offs[i]
		}
		for d := lo; d <= hi; d++ {
			p[d-lo] += e.sum(s.a+o+d, s.b+o+d)
		}
	}
	return p
}

func argmax(p []float64) int {
	best := 0
	for i, v := range p {
		if v > p[best] {
			best = i
		}
	}
	return best
}

// score rates shift i of a profile. Its prominence is the height of p[i]
// above the median shift, in units of the best competing shift at least
// peakWidth away: about 1 when nothing stands out, well above when one
// alignment explains the speech far better than any other. Its sharpness is
// p[i] against the top of its own peak, 1 when i is the top: it is what
// marks a list half a second or a second off. The score is their product.
func score(p []float64, i int) float64 {
	med, rival, near := rivals(p, i)
	height := p[i] - med
	if height <= 0 || rival <= 0 {
		return 0
	}
	return height / rival * height / (near - med)
}

// prominence is score without the sharpness factor.
func prominence(p []float64, i int) float64 {
	med, rival, _ := rivals(p, i)
	if rival <= 0 {
		return 0 // a flat profile: nothing stands out
	}
	return (p[i] - med) / rival
}

// rivals splits a profile at shift i into the shifts at least peakWidth
// away and the peak around i. It returns the median of the far shifts, how
// far the best of them rises above that median, and the top of the peak.
// With no far shift, rival is 0.
func rivals(p []float64, i int) (med, rival, near float64) {
	far := make([]float64, 0, len(p))
	near = p[i]
	for j, v := range p {
		if j <= i-peakWidth || j >= i+peakWidth {
			far = append(far, v)
		} else {
			near = max(near, v)
		}
	}
	if len(far) == 0 {
		return 0, 0, near
	}
	med = median(far)
	return med, slices.Max(far) - med, near
}

func median(v []float64) float64 {
	s := slices.Clone(v)
	slices.Sort(s)
	return s[len(s)/2]
}

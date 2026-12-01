package syncer

import (
	"cmp"
	"math"
	"slices"

	"github.com/mac-lucky/ai-lektor/internal/vad"
)

// Pieces handle a subtitle made for another cut of the video: an ad break or
// a scene the other release kept, so every stretch between cuts needs its own
// shift. One cue carries too little evidence to pick among thousands of
// shifts (across shifts its evidence varies more than it gains at the right
// one), so the choice is narrowed
// first: windows of a few minutes find their own best shift, and only shifts
// some window clearly prefers go to a Viterbi pass over the cues that pays a
// price per change, as alass does over all shifts. A piece whose shift the
// held-out test (see heldOut) does not confirm joins a neighbour.

const (
	windowFrames        = 240 * vad.Hz
	windowStep          = 60 * vad.Hz
	minWindowCues       = 15
	minWindowProminence = 1.4
	sameShift           = 25 // frames: candidate shifts closer than this are one
	// A change of shift costs this many times the evidence noise of one cue.
	splitCost = 8.0
	// A piece keeps its own shift only when its held-out score reaches this.
	minPieceScore = 2.0
	// Cues are held out in this many folds.
	folds = 5
	// A window agrees with the arrangement when its own peak is this close:
	// cut differences move whole scenes by seconds, while a window's peak
	// wanders a few tenths with how loosely its cues wrap the speech.
	agreeFrames = 100
	// Pieces settle on the exact top of their own peak within this distance
	// of the candidate they were given.
	refineFrames = 50
)

// candidates returns base and every shift within maxShift of it that the
// cues of some window prefer clearly, sorted, near duplicates merged.
func (e evidence) candidates(spans []span, base int) []int {
	cands := []int{base}
	byStart := func(s span, a int) int { return cmp.Compare(s.a, a) }
	last := spans[len(spans)-1].a
	for start := spans[0].a; start <= last; start += windowStep {
		lo, _ := slices.BinarySearchFunc(spans, start, byStart)
		hi, _ := slices.BinarySearchFunc(spans, start+windowFrames, byStart)
		if hi-lo < minWindowCues {
			continue
		}
		p := e.profile(spans[lo:hi], nil, base-maxShift, base+maxShift)
		if k := argmax(p); prominence(p, k) >= minWindowProminence {
			cands = append(cands, base+k-maxShift)
		}
	}
	slices.Sort(cands)
	out := cands[:1]
	for _, c := range cands[1:] {
		if c-out[len(out)-1] >= sameShift {
			out = append(out, c)
		}
	}
	return out
}

// cueNoise is the typical spread of one cue's evidence across shifts: what a
// cue gains by moving somewhere wrong by chance.
func (e evidence) cueNoise(spans []span, base int) float64 {
	var sum float64
	for _, s := range spans {
		var m, m2, n float64
		for d := -maxShift; d <= maxShift; d += vad.Hz / 2 {
			v := e.sum(s.a+base+d, s.b+base+d)
			m, m2, n = m+v, m2+v*v, n+1
		}
		m /= n
		sum += m2/n - m*m
	}
	return math.Sqrt(sum / float64(len(spans)))
}

// assign gives every span one of cands, maximising the evidence under all of
// them minus penalty per change of shift between consecutive spans.
func (e evidence) assign(spans []span, cands []int, penalty float64) []int {
	k, n := len(cands), len(spans)
	prev := make([]float64, k)
	cur := make([]float64, k)
	from := make([]int32, n*k)
	for i, s := range spans {
		best := argmax(prev)
		for j, d := range cands {
			v := e.sum(s.a+d, s.b+d)
			if i > 0 {
				if stay, jump := prev[j], prev[best]-penalty; stay >= jump {
					v += stay
					from[i*k+j] = int32(j)
				} else {
					v += jump
					from[i*k+j] = int32(best) // #nosec G115 -- best < k, a handful of candidate shifts
				}
			}
			cur[j] = v
		}
		prev, cur = cur, prev
	}
	offs := make([]int, n)
	j := argmax(prev)
	for i := n - 1; i >= 0; i-- {
		offs[i] = cands[j]
		j = int(from[i*k+j])
	}
	return offs
}

// run is spans [from, to) sharing one shift.
type run struct{ from, to, off int }

func runs(offs []int) []run {
	var rs []run
	for i, o := range offs {
		if len(rs) > 0 && rs[len(rs)-1].off == o {
			rs[len(rs)-1].to = i + 1
			continue
		}
		rs = append(rs, run{i, i + 1, o})
	}
	return rs
}

// settle refines every piece to the top of its own peak and gives a piece
// the held-out test does not confirm the shift of whichever confirmed
// neighbour explains its cues better; with none confirmed, everything gets
// base.
func (e evidence) settle(spans []span, offs []int, base int) {
	for range 4 {
		rs := runs(offs)
		if len(rs) == 1 {
			break
		}
		strong := make([]bool, len(rs))
		anyStrong := false
		for k, r := range rs {
			sp := spans[r.from:r.to]
			strong[k] = score(e.heldOut(sp, r.off), maxShift) >= minPieceScore
			anyStrong = anyStrong || strong[k]
			if strong[k] {
				top := r.off + e.top(sp, r.off)
				for i := r.from; i < r.to; i++ {
					offs[i] = top
				}
			}
		}
		if !anyStrong {
			for i := range offs {
				offs[i] = base
			}
			return
		}
		changed := false
		for k, r := range rs {
			if strong[k] {
				continue
			}
			var options []int
			for l := k - 1; l >= 0; l-- {
				if strong[l] {
					options = append(options, offs[rs[l].from])
					break
				}
			}
			for l := k + 1; l < len(rs); l++ {
				if strong[l] {
					options = append(options, offs[rs[l].from])
					break
				}
			}
			best, bestV := options[0], math.Inf(-1)
			for _, o := range options {
				var v float64
				for _, s := range spans[r.from:r.to] {
					v += e.sum(s.a+o, s.b+o)
				}
				if v > bestV {
					best, bestV = o, v
				}
			}
			for i := r.from; i < r.to; i++ {
				offs[i] = best
			}
			changed = true
		}
		if !changed {
			break
		}
	}
	if rs := runs(offs); len(rs) == 1 { // one piece: refine it like the others
		top := rs[0].off + e.top(spans, rs[0].off)
		for i := range offs {
			offs[i] = top
		}
	}
}

// top returns how far from off, within refineFrames, the evidence under
// spans peaks.
func (e evidence) top(spans []span, off int) int {
	p := e.profile(spans, nil, off-refineFrames, off+refineFrames)
	return argmax(p) - refineFrames
}

// heldOut returns the profile of spans that share shift off, scored on cues
// that did not choose it. The cues are dealt into folds, two neighbours at a
// time since neighbouring cues often sit on the same stretch of speech; the
// other folds find their best shift within maxShift of off, and the fold is
// scored there. A shift that fits by chance is not found again this way, so
// pieces cannot flatter a subtitle made for another video, yet each fit still
// sees most of the cues.
func (e evidence) heldOut(spans []span, off int) []float64 {
	parts := make([][]span, folds)
	for i, s := range spans {
		parts[i/2%folds] = append(parts[i/2%folds], s)
	}
	own := make([][]float64, folds)
	all := make([]float64, 2*maxShift+1)
	for f, part := range parts {
		own[f] = e.profile(part, nil, off-maxShift, off+maxShift)
		for i, v := range own[f] {
			all[i] += v
		}
	}
	out := make([]float64, 2*maxShift+1)
	rest := make([]float64, 2*maxShift+1)
	for f, part := range parts {
		if len(part) == 0 || len(part) == len(spans) {
			continue
		}
		for i := range rest {
			rest[i] = all[i] - own[f][i]
		}
		o := off + argmax(rest) - maxShift
		for i, v := range e.profile(part, nil, o-maxShift, o+maxShift) {
			out[i] += v
		}
	}
	return out
}

// heldOutScore is the score of a whole arrangement, every piece held out on
// its own.
func (e evidence) heldOutScore(spans []span, offs []int) float64 {
	p := make([]float64, 2*maxShift+1)
	for _, r := range runs(offs) {
		for i, v := range e.heldOut(spans[r.from:r.to], r.off) {
			p[i] += v
		}
	}
	return score(p, maxShift)
}

// agreement returns the share of cues, in windows of windowFrames, whose
// window on its own peaks within agreeFrames of where the arrangement put
// it. Windows with too few cues to tell are left out; with none left the
// answer is 1. A subtitle half of which is still a cut away scores about 0.5
// here however clear the other half is.
func (e evidence) agreement(spans []span, offs []int) float64 {
	var agree, total int
	for from := 0; from < len(spans); {
		end := spans[from].a + offs[from] + windowFrames
		to := from
		for to < len(spans) && spans[to].a+offs[to] < end {
			to++
		}
		if to-from >= minWindowCues {
			p := e.profile(spans[from:to], offs[from:to], -maxShift, maxShift)
			total += to - from
			if d := argmax(p) - maxShift; d >= -agreeFrames && d <= agreeFrames {
				agree += to - from
			}
		}
		from = to
	}
	if total == 0 {
		return 1
	}
	return float64(agree) / float64(total)
}

// resolveOverlaps returns which spans to keep: where a piece moved onto its
// neighbour, the cues that land on top of another piece's cues would be
// voiced over each other, so of each such pair the one with less speech
// under it goes. Overlaps inside one piece were in the file already and stay.
func (e evidence) resolveOverlaps(spans []span, offs []int) []bool {
	keep := make([]bool, len(spans))
	for i := range keep {
		keep[i] = true
	}
	weight := func(i int) float64 {
		s := spans[i]
		return e.sum(s.a+offs[i], s.b+offs[i]) / float64(max(s.b-s.a, 1))
	}
	last := -1 // the kept span that ends latest so far
	for i := range spans {
		if last >= 0 && offs[i] != offs[last] && spans[i].a+offs[i] < spans[last].b+offs[last] {
			if weight(i) < weight(last) {
				keep[i] = false
				continue
			}
			keep[last] = false
		}
		if last < 0 || !keep[last] || spans[i].b+offs[i] > spans[last].b+offs[last] {
			last = i
		}
	}
	return keep
}

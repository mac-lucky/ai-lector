// Package schedule decides where each lektor line starts and how fast it is read.
//
// A Polish lektor starts a moment after the actor and never talks over the
// previous line. Each line gets the time until the next cue; a line that does
// not fit is read up to maxTempo faster, and only then pushes the next line later.
package schedule

import (
	"math"
	"unicode/utf8"

	"github.com/mac-lucky/ai-lektor/internal/subs"
)

// SpeechCPS is the Polish read-aloud pace in characters per second, used to
// guess clip lengths before any audio exists, so the LLM pass knows which
// cues to shorten.
const SpeechCPS = 14.0

const (
	// tail is how long a line may run past its own cue when nothing follows soon.
	tail = 1.2
	// minGap keeps two lines from running into each other.
	minGap = 0.08
	// minSlot is the least time any cue is given, however tight the cues are.
	minSlot = 0.3
)

// Placement is where one line plays.
type Placement struct {
	Start  float64 // seconds in the video
	Tempo  float64 // extra speed-up applied to the clip, >= 1
	Length float64 // seconds the clip lasts after the speed-up
	Late   float64 // seconds behind where the line should have started
}

// Slots is the time each cue may speak for: until the next cue, or a little past its own end.
func Slots(cues []subs.Cue) []float64 {
	out := make([]float64, len(cues))
	for i, c := range cues {
		limit := c.End + tail
		if i+1 < len(cues) {
			limit = math.Min(limit, cues[i+1].Start)
		}
		out[i] = math.Max(limit-c.Start, minSlot)
	}
	return out
}

// CharLimits is a character budget for every cue whose text will not fit its slot, else 0.
func CharLimits(cues []subs.Cue, texts []string, maxTempo float64) []int {
	slots := Slots(cues)
	n := min(len(slots), len(texts))
	limits := make([]int, n)
	for i := range n {
		budget := int(slots[i] * SpeechCPS * maxTempo)
		if utf8.RuneCountInString(texts[i]) > budget {
			limits[i] = budget
		}
	}
	return limits
}

// Place positions every clip (durations in seconds at tempo 1) without overlaps.
func Place(cues []subs.Cue, durations []float64, lag, maxTempo float64) []Placement {
	n := min(len(cues), len(durations))
	out := make([]Placement, n)
	prevEnd := math.Inf(-1)
	for i := range n {
		c, d := cues[i], durations[i]
		target := c.Start + lag
		start := math.Max(target, prevEnd+minGap)
		var room float64
		if i+1 < len(cues) {
			room = cues[i+1].Start + lag - minGap - start
		} else {
			room = c.End + tail - start
		}
		tempo := 1.0
		if room <= 0 {
			tempo = maxTempo
		} else if d > room {
			tempo = math.Min(d/room, maxTempo)
		}
		length := d / tempo
		out[i] = Placement{Start: start, Tempo: tempo, Length: length, Late: start - target}
		prevEnd = start + length
	}
	return out
}

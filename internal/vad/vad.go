// Package vad finds speech in audio, as one boolean per 10 ms.
//
// It runs Silero VAD, a small neural detector. WebRTC's detector was
// measured first and rejected: on sitcom and cartoon episodes it marks
// laughter, music and effects as speech (79% of a Friends episode at
// aggressiveness 2), which leaves too little contrast to tell a synced
// subtitle from one a second off. With synced subtitles as the label, Silero
// separates speech frames with an AUC of 0.87 to 0.92 on three episodes,
// WebRTC at aggressiveness 2 or 3 with 0.61 to 0.71.
package vad

// Hz is how many mask entries there are per second.
const Hz = 100

// Rate is the sample rate SpeechMask and Probabilities expect.
const Rate = 16000

const frame = Rate / Hz

// Thresholds with hysteresis, as Silero's own get_speech_timestamps uses
// them: speech starts at onProb and lasts until the probability drops below
// offProb, so a syllable that dips briefly does not split a phrase.
const (
	onProb  = 0.5
	offProb = 0.35
)

// SpeechMask returns one bool per 10 ms of 16 kHz mono audio: whether it holds speech.
func SpeechMask(pcm []int16) ([]bool, error) {
	probs, err := Probabilities(pcm)
	if err != nil {
		return nil, err
	}
	mask := make([]bool, len(probs))
	on := false
	for i, p := range probs {
		if on {
			on = p >= offProb
		} else {
			on = p >= onProb
		}
		mask[i] = on
	}
	return mask, nil
}

// Probabilities returns Silero's speech probability for every 10 ms of 16 kHz
// mono audio. The model steps every 32 ms; each 10 ms frame takes the step
// that holds its middle.
func Probabilities(pcm []int16) ([]float32, error) {
	steps, err := stepProbs(pcm)
	if err != nil {
		return nil, err
	}
	n := len(pcm) / frame
	out := make([]float32, n)
	for i := range out {
		out[i] = steps[min((i*frame+frame/2)/chunk, len(steps)-1)]
	}
	return out, nil
}

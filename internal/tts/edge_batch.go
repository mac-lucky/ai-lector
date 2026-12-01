package tts

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"slices"
	"strings"
	"time"
	"unicode"
)

// mark is a sentence or word boundary the service reports with the audio.
type mark struct {
	sentence   bool
	start, end time.Duration
	text       string
}

// parseMarks reads an audio.metadata message; offsets come in 100 ns ticks.
// Only the two boundary kinds are decoded, so another kind in a new shape
// costs nothing.
func parseMarks(body []byte) ([]mark, error) {
	var msg struct {
		Metadata []struct {
			Type string
			Data json.RawMessage
		}
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		return nil, fmt.Errorf("edge metadata: %w", err)
	}
	var marks []mark
	for _, m := range msg.Metadata {
		if m.Type != "SentenceBoundary" && m.Type != "WordBoundary" {
			continue
		}
		var d struct {
			Offset, Duration int64
			Text             struct{ Text string }
		}
		if err := json.Unmarshal(m.Data, &d); err != nil {
			return nil, fmt.Errorf("edge %s: %w", m.Type, err)
		}
		start := time.Duration(d.Offset) * 100
		marks = append(marks, mark{
			sentence: m.Type == "SentenceBoundary",
			start:    start,
			end:      start + time.Duration(d.Duration)*100,
			text:     html.UnescapeString(d.Text.Text),
		})
	}
	return marks, nil
}

// span is where one text's speech sits in a batch's audio.
type span struct{ start, end time.Duration }

// minPause is the least silence between two texts that a cut can go in.
const minPause = 100 * time.Millisecond

// align finds each text's speech in turn. Its sentences, in order, must add up
// to it, and so must the words between its first sentence and the next text's:
// the first sentence gives the start, the last word the end. The words check
// keeps a line the service spoke without a sentence mark of its own out of
// the clip before it. A word goes by its middle: the service rounds word and
// sentence offsets apart, so a text's first word can start a hair before its
// sentence.
//
// It stops at the first text that does not add up or leaves no pause before
// the next, and also returns where the sentence after the last aligned text
// starts (-1 when none follows).
func align(texts []string, marks []mark) ([]span, time.Duration) {
	var sentences, words []mark
	for _, m := range marks {
		if m.sentence {
			sentences = append(sentences, m)
		} else {
			words = append(words, m)
		}
	}
	byStart := func(a, b mark) int { return cmp.Compare(a.start, b.start) }
	slices.SortStableFunc(sentences, byStart)
	slices.SortStableFunc(words, byStart)

	var starts []time.Duration
	j := 0
	for _, t := range texts {
		want, got, first := key(t), "", j
		for len(got) < len(want) && j < len(sentences) {
			got += key(sentences[j].text)
			j++
		}
		if want == "" || got != want {
			j = first
			break
		}
		starts = append(starts, sentences[first].start)
	}
	next := time.Duration(-1)
	if j < len(sentences) {
		next = sentences[j].start
	}

	spans := make([]span, 0, len(starts))
	for i, start := range starts {
		bound := next
		if i+1 < len(starts) {
			bound = starts[i+1]
		}
		end, spoken := time.Duration(-1), ""
		for _, w := range words {
			if mid := (w.start + w.end) / 2; mid >= start && (bound < 0 || mid < bound) {
				end = max(end, w.end)
				spoken += key(w.text)
			}
		}
		if spoken != key(texts[i]) || (bound >= 0 && bound-end < minPause) {
			return spans, start
		}
		spans = append(spans, span{start, end})
	}
	return spans, next
}

// key is a text's letters and digits in lower case: what a text and the
// sentences the service found in it must agree on.
func key(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// cutTimes is where to cut a batch's audio into the aligned texts: from the
// start, halfway through each pause between them, and after the last halfway
// to the next sentence, or at the end of the audio (-1) when none follows.
func cutTimes(spans []span, next time.Duration) []time.Duration {
	if len(spans) == 0 {
		return nil
	}
	cuts := make([]time.Duration, len(spans)+1)
	for i := 1; i < len(spans); i++ {
		cuts[i] = (spans[i-1].end + spans[i].start) / 2
	}
	cuts[len(spans)] = -1
	if next >= 0 {
		cuts[len(spans)] = (spans[len(spans)-1].end + next) / 2
	}
	return cuts
}

// cutMP3 splits an MP3 stream at the given times (-1 is the end) on frame
// boundaries. Frames decode on their own apart from the bit reservoir, which
// a cut inside a pause costs at most a frame of silence.
func cutMP3(audio []byte, cuts []time.Duration) ([][]byte, error) {
	if len(cuts) < 2 {
		return nil, nil
	}
	starts, frame, err := mp3Frames(audio)
	if err != nil {
		return nil, err
	}
	offset := func(t time.Duration) int {
		k := int(t / frame)
		if t < 0 || k >= len(starts) {
			return len(audio)
		}
		return starts[k]
	}
	clips := make([][]byte, len(cuts)-1)
	for i := range clips {
		clips[i] = audio[offset(cuts[i]):offset(cuts[i+1])]
	}
	return clips, nil
}

var (
	// mp3Bitrates is Layer III kbit/s by bitrate index: MPEG 1, then MPEG 2 and 2.5.
	mp3Bitrates = [2][16]int{
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},
	}
	// mp3Rates is MPEG 1 Hz by sample-rate index; MPEG 2 halves it, 2.5 quarters it.
	mp3Rates = [3]int{44100, 48000, 32000}
)

// mp3Frames returns where each frame of an MPEG Layer III stream starts and
// how long one plays, after an ID3v2 tag if there is one. A truncated last
// frame is left to the decoder.
func mp3Frames(b []byte) ([]int, time.Duration, error) {
	pos := 0
	if len(b) >= 10 && string(b[:3]) == "ID3" {
		pos = 10 + (int(b[6]&0x7f)<<21 | int(b[7]&0x7f)<<14 | int(b[8]&0x7f)<<7 | int(b[9]&0x7f))
	}
	var starts []int
	var frame time.Duration
	for pos+4 <= len(b) {
		h := b[pos : pos+4]
		version, layer := h[1]>>3&3, h[1]>>1&3
		if h[0] != 0xff || h[1]&0xe0 != 0xe0 || version == 1 || layer != 1 {
			return nil, 0, fmt.Errorf("mp3: no Layer III frame at byte %d", pos)
		}
		table, samples, coef, rate := 0, 1152, 144, 0
		if version != 3 {
			table, samples, coef = 1, 576, 72
		}
		bitrate := mp3Bitrates[table][h[2]>>4]
		if i := h[2] >> 2 & 3; i < 3 {
			rate = mp3Rates[i] / [4]int{4, 0, 2, 1}[version] // by version: 2.5, reserved, 2, 1
		}
		if bitrate == 0 || rate == 0 {
			return nil, 0, fmt.Errorf("mp3: unsupported frame header at byte %d", pos)
		}
		d := time.Duration(samples) * time.Second / time.Duration(rate)
		if frame == 0 {
			frame = d
		} else if d != frame {
			return nil, 0, errors.New("mp3: sample rate changes mid-stream")
		}
		starts = append(starts, pos)
		pos += coef*bitrate*1000/rate + int(h[2]>>1&1)
	}
	if len(starts) == 0 {
		return nil, 0, errors.New("mp3: no frames")
	}
	return starts, frame, nil
}

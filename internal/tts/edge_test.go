package tts

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// testdata/sec_ms_gec.txt holds tokens edge-tts 7.3.1 generated for fixed times.
func TestSecMSGECMatchesEdgeTTS(t *testing.T) {
	f, err := os.Open("testdata/sec_ms_gec.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		ts, want, ok := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		if !ok {
			continue
		}
		sec, err := strconv.ParseFloat(ts, 64)
		if err != nil {
			t.Fatal(err)
		}
		if got := secMSGEC(int64(math.Floor(sec))); got != want {
			t.Errorf("token for %s differs from edge-tts", ts)
		}
		n++
	}
	if n == 0 {
		t.Fatal("no reference tokens")
	}
}

func TestEdgeVoiceName(t *testing.T) {
	cases := map[string]string{
		"pl-PL-MarekNeural":            "Microsoft Server Speech Text to Speech Voice (pl-PL, MarekNeural)",
		"zh-CN-liaoning-XiaobeiNeural": "Microsoft Server Speech Text to Speech Voice (zh-CN-liaoning, XiaobeiNeural)",
		"Microsoft Server Speech Text to Speech Voice (pl-PL, ZofiaNeural)": "Microsoft Server Speech Text to Speech Voice (pl-PL, ZofiaNeural)",
	}
	for in, want := range cases {
		if got := edgeVoice(in); got != want {
			t.Errorf("edgeVoice(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPercent(t *testing.T) {
	for rate, want := range map[float64]string{1: "+0%", 1.15: "+15%", 0.9: "-10%", 1.005: "+0%"} {
		if got := percent(rate); got != want {
			t.Errorf("percent(%v) = %q, want %q", rate, got, want)
		}
	}
}

// TestEdgeLive talks to the real service; it runs only with AI_LECTOR_EDGE_LIVE=1.
func TestEdgeLive(t *testing.T) {
	if os.Getenv("AI_LECTOR_EDGE_LIVE") != "1" {
		t.Skip("set AI_LECTOR_EDGE_LIVE=1 to call speech.platform.bing.com")
	}
	b := newEdge(Settings{Voice: "pl-PL-MarekNeural", Rate: 1.1, TimeoutSec: 30})
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	audio, err := b.Synth(ctx, "Dzień dobry, to jest próba lektora.")
	if err != nil {
		t.Fatal(err)
	}
	if len(audio) < 2000 {
		t.Fatalf("only %d bytes of audio", len(audio))
	}
	if out := os.Getenv("AI_LECTOR_EDGE_OUT"); out != "" {
		_ = os.WriteFile(out, audio, 0o644)
	}
}

func TestEdgeQueryIsStripped(t *testing.T) {
	in := `failed to send handshake request: Get "https://speech.platform.bing.com/consumer/speech/synthesize/readaloud/edge/v1?TrustedClientToken=X&ConnectionId=a&Sec-MS-GEC=B&Sec-MS-GEC-Version=2-1": dial tcp: i/o timeout`
	got := edgeQuery.ReplaceAllString(in, "")
	if strings.Contains(got, "TrustedClientToken") || strings.Contains(got, "Sec-MS-GEC") || !strings.Contains(got, "i/o timeout") {
		t.Fatalf("got %q", got)
	}
}

// probeMarks are what the service sent for five lines, one per line.
func probeMarks() []mark {
	ms := func(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
	sent := func(start, dur float64, text string) mark {
		return mark{sentence: true, start: ms(start), end: ms(start + dur), text: text}
	}
	word := func(start, dur float64, text string) mark {
		return mark{start: ms(start), end: ms(start + dur), text: text}
	}
	return []mark{
		word(0.1, 0.237, "Nie"), word(0.338, 0.362, "wiem"), word(0.875, 0.062, "o"),
		sent(0.1, 2.55, "Nie wiem, o czym mówisz."),
		word(0.938, 0.212, "czym"), word(1.15, 0.613, "mówisz"),
		// With a rate set, a first word can start just before its sentence.
		word(2.59998, 0.45, "Phil"), sent(2.6, 2.438, "Phil, daj spokój"), word(3.263, 0.225, "daj"), word(3.487, 0.625, "spokój"),
		word(5.037, 0.375, "Mam"), sent(5.037, 2.275, "Mam 12 lat."), word(5.412, 0.975, "12 lat"),
		word(7.312, 0.662, "Dr"), word(7.975, 0.588, "Kowalski"), word(8.562, 0.325, "przyjdzie"),
		sent(7.312, 3.188, "Dr. Kowalski przyjdzie o 5."), word(8.887, 0.05, "o"),
		sent(10.5, 1.575, "Ok."), word(8.938, 0.625, "5."), word(10.5, 0.625, "Ok."),
		word(12.075, 0.3, "Gdzie"), sent(12.075, 1.863, "Gdzie jest Luke?"), word(12.375, 0.237, "jest"), word(12.613, 0.4, "Luke"),
	}
}

func TestAlignCutsInThePauses(t *testing.T) {
	texts := []string{"Nie wiem, o czym mówisz.", "Phil, daj spokój", "Mam 12 lat. Dr. Kowalski przyjdzie o 5.", "Ok.", "Gdzie jest Luke?"}
	spans, next := align(texts, probeMarks())
	if len(spans) != 5 || next != -1 {
		t.Fatalf("%d spans, next %v", len(spans), next)
	}
	cuts := cutTimes(spans, next)
	// Speech (from silencedetect on the reply): 0.21-1.76, 2.69-4.10, 5.16-9.54, 10.63-11.12, 12.19-13.01.
	want := []float64{0, 2.18, 4.57, 10.03, 11.6}
	for i, w := range want {
		if d := cuts[i].Seconds() - w; d < -0.01 || d > 0.01 {
			t.Errorf("cut %d at %v, want %.2fs", i, cuts[i], w)
		}
	}
	if cuts[5] != -1 {
		t.Errorf("last cut %v, want the end", cuts[5])
	}
}

func TestAlignStopsAtATextReadDifferently(t *testing.T) {
	texts := []string{"Nie wiem, o czym mówisz.", "Phil, daj spokój", "Mam 13 lat. Dr. Kowalski przyjdzie o 5.", "Ok."}
	spans, next := align(texts, probeMarks())
	if len(spans) != 2 || next != 5037*time.Millisecond {
		t.Fatalf("%d spans, next %v", len(spans), next)
	}
	if cuts := cutTimes(spans, next); cuts[2] != (4112*time.Millisecond+5037*time.Millisecond)/2 {
		t.Fatalf("cut after the last aligned text at %v", cuts[2])
	}
	if spans, _ := align([]string{"..."}, probeMarks()); len(spans) != 0 {
		t.Fatal("a text without letters aligned")
	}
}

// A line the service spoke without a sentence mark of its own must not end
// up in the clip of the line before it.
func TestAlignKeepsAnUnmarkedLineOutOfTheClipBefore(t *testing.T) {
	marks := []mark{
		{sentence: true, start: 100 * time.Millisecond, end: 1300 * time.Millisecond, text: "Tak."},
		{start: 100 * time.Millisecond, end: 400 * time.Millisecond, text: "Tak."},
		{start: 1300 * time.Millisecond, end: 1600 * time.Millisecond, text: "Nie"},
		{start: 1600 * time.Millisecond, end: 2400 * time.Millisecond, text: "wiem."},
		{sentence: true, start: 3400 * time.Millisecond, end: 4000 * time.Millisecond, text: "Chodź."},
		{start: 3400 * time.Millisecond, end: 3900 * time.Millisecond, text: "Chodź."},
	}
	if spans, _ := align([]string{"Tak.", "Nie wiem.", "Chodź."}, marks); len(spans) != 0 {
		t.Fatalf("aligned %v, but the first clip would hold the second line too", spans)
	}
}

func TestCutMP3OnFrameBoundaries(t *testing.T) {
	// MPEG 2 Layer III, 48 kbit/s, 24 kHz, as the service sends: 144-byte frames of 24 ms.
	frame := append([]byte{0xff, 0xf3, 0x64, 0xc4}, make([]byte, 140)...)
	audio := bytes.Repeat(frame, 10)
	starts, d, err := mp3Frames(audio)
	if err != nil || len(starts) != 10 || d != 24*time.Millisecond || starts[3] != 432 {
		t.Fatalf("frames %v, %v, %v", starts, d, err)
	}
	clips, err := cutMP3(audio, []time.Duration{0, 50 * time.Millisecond, -1})
	if err != nil || len(clips) != 2 || len(clips[0]) != 288 || len(clips[1]) != 1152 {
		t.Fatalf("clips %d, %v", len(clips), err)
	}
	if _, _, err := mp3Frames([]byte("RIFF....WAVEfmt ")); err == nil {
		t.Fatal("a WAV file passed as MP3")
	}
}

// TestEdgeBatchLive reads a batch from the real service and checks each clip
// decodes to speech; it runs only with AI_LECTOR_EDGE_LIVE=1.
func TestEdgeBatchLive(t *testing.T) {
	if os.Getenv("AI_LECTOR_EDGE_LIVE") != "1" {
		t.Skip("set AI_LECTOR_EDGE_LIVE=1 to call speech.platform.bing.com")
	}
	b := newEdge(Settings{Voice: "pl-PL-MarekNeural", Rate: 1.1, TimeoutSec: 60})
	texts := []string{"Nie wiem, o czym mówisz.", "Phil, daj spokój", "Tom & Jerry", "Mam 12 lat. Dr. Kowalski przyjdzie o 5.", "Ok."}
	clips, err := b.SynthBatch(context.Background(), texts)
	if err != nil {
		t.Fatal(err)
	}
	if len(clips) != len(texts) {
		t.Fatalf("%d of %d lines cut out", len(clips), len(texts))
	}
	for i, c := range clips {
		if len(c) < 2000 {
			t.Errorf("clip %d: %d bytes", i, len(c))
		}
		if out := os.Getenv("AI_LECTOR_EDGE_OUT"); out != "" {
			_ = os.WriteFile(fmt.Sprintf("%s.%d.mp3", out, i), c, 0o644)
		}
	}
}

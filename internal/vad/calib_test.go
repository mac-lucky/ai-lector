package vad

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Calibration against real episodes, which cannot ship with a public repo.
// AILECTOR_CALIB names a directory of 16 kHz mono WAVs; a <stem>.silero.f32
// next to a WAV (raw float32 per 10 ms, from onnxruntime) is compared with
// the Go model.
func calibDir(t *testing.T) string {
	dir := os.Getenv("AILECTOR_CALIB")
	if dir == "" {
		t.Skip("AILECTOR_CALIB is not set")
	}
	return dir
}

// readWAV returns the samples of a 16-bit PCM WAV, trusting its header.
func readWAV(t *testing.T, path string) []int16 {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 12; i+8 <= len(b); {
		id, size := string(b[i:i+4]), int(binary.LittleEndian.Uint32(b[i+4:]))
		if id == "data" {
			data := b[i+8 : min(i+8+size, len(b))]
			pcm := make([]int16, len(data)/2)
			if _, err := binary.Decode(data, binary.LittleEndian, pcm); err != nil {
				t.Fatal(err)
			}
			return pcm
		}
		i += 8 + size + size%2
	}
	t.Fatalf("%s: no data chunk", path)
	return nil
}

func TestCalibAgainstOnnxruntime(t *testing.T) {
	dir := calibDir(t)
	wavs, _ := filepath.Glob(filepath.Join(dir, "*.wav"))
	for _, wav := range wavs {
		b, err := os.ReadFile(strings.TrimSuffix(wav, ".wav") + ".silero.f32")
		if err != nil {
			continue
		}
		ref := make([]float32, len(b)/4)
		if _, err := binary.Decode(b, binary.LittleEndian, ref); err != nil {
			t.Fatal(err)
		}
		pcm := readWAV(t, wav)
		start := time.Now()
		got, err := Probabilities(pcm)
		if err != nil {
			t.Fatal(err)
		}
		took := time.Since(start)
		var worst float64
		var speech int
		n := min(len(got), len(ref))
		for i := range n {
			worst = max(worst, math.Abs(float64(got[i]-ref[i])))
			if got[i] >= onProb {
				speech++
			}
		}
		t.Logf("%s: %.0f s of audio in %v, max diff %.2g, speech %.2f",
			filepath.Base(wav), float64(len(pcm))/Rate, took.Round(time.Millisecond), worst, float64(speech)/float64(n))
		if worst > 1e-3 {
			t.Errorf("%s: differs from onnxruntime by %g", filepath.Base(wav), worst)
		}
	}
}

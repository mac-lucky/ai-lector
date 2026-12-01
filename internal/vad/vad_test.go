package vad

import (
	"math"
	"testing"
)

// synthetic is a buzzy vowel pulsing at 3 Hz over faint noise for 1.5 s, then
// the noise alone. Integer noise keeps it bit-identical to the Python script
// that produced onnxruntimeProbs.
func synthetic() []int16 {
	const n = Rate * 3
	pcm := make([]int16, n)
	st := int64(1)
	for i := range pcm {
		st = (st*1103515245 + 12345) % (1 << 31)
		noise := (st>>16)%601 - 300
		t := float64(i) / Rate
		v := 0.0
		for h := 1; h <= 10; h++ {
			v += math.Sin(2*math.Pi*140*float64(h)*t) / float64(h)
		}
		env := 0.5 * (1 - math.Cos(2*math.Pi*3*t))
		s := noise
		if i < n/2 {
			s += int64(math.RoundToEven(6000 * env * v / 3))
		}
		pcm[i] = int16(s)
	}
	return pcm
}

// onnxruntime 1.23 on silero_vad.onnx, one value per 512-sample step of synthetic().
var onnxruntimeProbs = []float32{
	0.095105, 0.830369, 0.954294, 0.942774, 0.926898, 0.869873, 0.752887, 0.774170, 0.874336, 0.936927,
	0.917471, 0.931601, 0.960350, 0.848873, 0.708252, 0.471388, 0.440489, 0.348330, 0.441516, 0.571944,
	0.599563, 0.721296, 0.641773, 0.631600, 0.334837, 0.143060, 0.132356, 0.059442, 0.069290, 0.130650,
	0.252858, 0.148475, 0.171540, 0.152651, 0.046912, 0.033727, 0.023526, 0.012208, 0.013642, 0.030658,
	0.069231, 0.080836, 0.148398, 0.103637, 0.055911, 0.021581, 0.028973, 0.100636, 0.032639, 0.036877,
	0.033478, 0.016649, 0.012426, 0.009198, 0.011266, 0.008337, 0.007051, 0.004861, 0.010089, 0.005397,
	0.005398, 0.005916, 0.006398, 0.003872, 0.003520, 0.002981, 0.004149, 0.003435, 0.004978, 0.003274,
	0.003015, 0.003509, 0.004184, 0.003644, 0.002665, 0.002650, 0.002578, 0.002172, 0.002753, 0.002858,
	0.003135, 0.002383, 0.002314, 0.002901, 0.004421, 0.002706, 0.003889, 0.002181, 0.002005, 0.001851,
	0.002847, 0.002129, 0.001920,
}

func TestMatchesOnnxruntime(t *testing.T) {
	pcm := synthetic()
	var sum int64
	for _, s := range pcm {
		sum += int64(s)
	}
	if sum != -195302 || pcm[1234] != -812 {
		t.Fatalf("synthetic signal differs from the reference script: sum %d, pcm[1234] %d", sum, pcm[1234])
	}
	got, err := stepProbs(pcm)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range onnxruntimeProbs {
		if d := math.Abs(float64(got[i] - want)); d > 1e-4 {
			t.Errorf("step %d: %.6f, onnxruntime %.6f", i, got[i], want)
		}
	}
}

func TestSpeechMask(t *testing.T) {
	pcm := synthetic()
	mask, err := SpeechMask(pcm)
	if err != nil {
		t.Fatal(err)
	}
	if len(mask) != len(pcm)/frame {
		t.Fatalf("%d frames for %d samples", len(mask), len(pcm))
	}
	// Silero hears speech through the first half second of the vowel and on
	// and off after that; the noise alone is never speech.
	var voiced int
	for i, on := range mask {
		if i < 150 && on {
			voiced++
		}
		if i >= 160 && on {
			t.Fatalf("frame %d: noise taken for speech", i)
		}
	}
	if voiced < 50 {
		t.Errorf("only %d of 150 vowel frames are speech", voiced)
	}
}

func TestSilence(t *testing.T) {
	mask, err := SpeechMask(make([]int16, Rate*2+77))
	if err != nil {
		t.Fatal(err)
	}
	if len(mask) != 200 {
		t.Fatalf("%d frames, want 200", len(mask))
	}
	for i, on := range mask {
		if on {
			t.Fatalf("frame %d of silence is speech", i)
		}
	}
	if m, err := SpeechMask(nil); err != nil || len(m) != 0 {
		t.Fatalf("empty input: %v, %v", m, err)
	}
}

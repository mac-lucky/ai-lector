package vad

import (
	_ "embed"
	"fmt"
	"math"
	"runtime"
	"sync"
)

// silero_vad.onnx is Silero VAD v6.2 (MIT, see LICENSE.silero), unmodified:
// https://github.com/snakers4/silero-vad/raw/v6.2.3/src/silero_vad/data/silero_vad.onnx
// sha256 1a153a22f4509e292a94e67d6f9b85e8deb25b4988682b7e174c65279d8788e3
//
// Its 16 kHz branch is small (an STFT, four convolutions, one LSTM cell), so
// it runs here in plain Go: the image needs no cgo and no ONNX runtime, and
// the probabilities match onnxruntime's to about 1e-5.
//
//go:embed silero_vad.onnx
var sileroONNX []byte

const (
	chunk   = 512 // new samples per model step (32 ms)
	overlap = 64  // samples of the previous chunk the model sees again
	window  = overlap + chunk
	padded  = window + 64 // the STFT reflect-pads 64 samples on the right
	nfft    = 256
	hop     = 128
	bins    = nfft/2 + 1
	frames  = (padded-nfft)/hop + 1
	hidden  = 128
)

type conv struct {
	w       []float32 // out x in x 3
	b       []float32
	in, out int
	stride  int
}

type silero struct {
	basis    []float32 // 2*bins x nfft: real rows, then imaginary rows
	enc      [4]conv
	wih, whh []float32 // 4*hidden x hidden, PyTorch gate order i, f, g, o
	bias     []float32 // bias_ih + bias_hh
	outW     []float32
	outB     float32
}

var (
	modelOnce sync.Once
	model     *silero
	modelErr  error
)

func loadModel() (*silero, error) {
	modelOnce.Do(func() { model, modelErr = parseSilero(sileroONNX) })
	return model, modelErr
}

func parseSilero(onnx []byte) (*silero, error) {
	consts, err := onnxConstants(onnx)
	if err != nil {
		return nil, err
	}
	// The export inlines each If branch with this prefix; "then" is sr == 16000.
	const prefix = "If_0_then_branch__Inline_0__"
	get := func(name string, dims ...int) ([]float32, error) {
		t, ok := consts[prefix+name]
		if !ok {
			return nil, fmt.Errorf("silero: no %s in the model", name)
		}
		if fmt.Sprint(t.dims) != fmt.Sprint(dims) {
			return nil, fmt.Errorf("silero: %s has shape %v, want %v", name, t.dims, dims)
		}
		return t.data, nil
	}
	m := &silero{}
	var errs []error
	must := func(v []float32, err error) []float32 {
		errs = append(errs, err)
		return v
	}
	m.basis = must(get("stft.forward_basis_buffer", 2*bins, 1, nfft))
	shapes := [4][3]int{{128, bins, 1}, {64, 128, 2}, {64, 64, 2}, {128, 64, 1}}
	for i, s := range shapes {
		name := fmt.Sprintf("encoder.%d.reparam_conv.", i)
		m.enc[i] = conv{
			w:  must(get(name+"weight", s[0], s[1], 3)),
			b:  must(get(name+"bias", s[0])),
			in: s[1], out: s[0], stride: s[2],
		}
	}
	m.wih = must(get("decoder.rnn.weight_ih", 4*hidden, hidden))
	m.whh = must(get("decoder.rnn.weight_hh", 4*hidden, hidden))
	bih := must(get("decoder.rnn.bias_ih", 4*hidden))
	bhh := must(get("decoder.rnn.bias_hh", 4*hidden))
	m.outW = must(get("decoder.decoder.2.weight", 1, hidden, 1))
	outB := must(get("decoder.decoder.2.bias", 1))
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	m.bias = make([]float32, 4*hidden)
	for i := range m.bias {
		m.bias[i] = bih[i] + bhh[i]
	}
	m.outB = outB[0]
	return m, nil
}

// apply runs a kernel-3, padding-1 convolution and a ReLU over in
// (channels x n, channel-major) into out, and returns the output length.
// zp gets in with a zero on each side of every channel, so the taps need no
// bounds checks; it needs room for channels x (n+2). Four output channels
// run at once: their sums do not depend on each other, so the CPU overlaps
// them, and each still adds its taps in the order one at a time would.
func (c *conv) apply(in []float32, n int, zp, out []float32) int {
	w := n + 2
	for i := 0; i < c.in; i++ {
		row := zp[i*w : (i+1)*w]
		row[0], row[w-1] = 0, 0
		copy(row[1:], in[i*n:(i+1)*n])
	}
	m := (n-1)/c.stride + 1
	l := c.in * 3
	for o := 0; o < c.out; o += 4 { // every layer has a multiple of 4 outputs
		k0, k1, k2, k3 := c.w[o*l:][:l], c.w[(o+1)*l:][:l], c.w[(o+2)*l:][:l], c.w[(o+3)*l:][:l]
		for t := 0; t < m; t++ {
			s0, s1, s2, s3 := c.b[o], c.b[o+1], c.b[o+2], c.b[o+3]
			for i := 0; i < c.in; i++ {
				x := zp[i*w+t*c.stride:][:3]
				s0 = taps(s0, k0[3*i:], x)
				s1 = taps(s1, k1[3*i:], x)
				s2 = taps(s2, k2[3*i:], x)
				s3 = taps(s3, k3[3*i:], x)
			}
			out[o*m+t] = max(s0, 0)
			out[(o+1)*m+t] = max(s1, 0)
			out[(o+2)*m+t] = max(s2, 0)
			out[(o+3)*m+t] = max(s3, 0)
		}
	}
	return m
}

// taps adds one channel's three weighted samples to s.
func taps(s float32, k, x []float32) float32 {
	s += k[0] * x[0]
	s += k[1] * x[1]
	s += k[2] * x[2]
	return s
}

// scratch holds one goroutine's buffers for encode.
type scratch struct {
	pad  [padded]float32
	mag  [bins * frames]float32
	a, b [128 * frames]float32
	zp   [bins * (frames + 2)]float32 // conv input with its zero padding
}

// encode runs everything before the LSTM for one step: x is the 64 context
// samples followed by the 512 new ones; out gets hidden features.
func (m *silero) encode(x []float32, s *scratch, out []float32) {
	p := s.pad[:]
	copy(p, x)
	for j := 0; j < padded-window; j++ { // reflect, without repeating the edge sample
		p[window+j] = x[window-2-j]
	}
	for k := 0; k < bins; k++ {
		re := m.basis[k*nfft : (k+1)*nfft]
		im := m.basis[(bins+k)*nfft : (bins+k+1)*nfft]
		for t := 0; t < frames; t++ {
			seg := p[t*hop : t*hop+nfft]
			var r, i float32
			for n, v := range seg {
				r += re[n] * v
				i += im[n] * v
			}
			s.mag[k*frames+t] = float32(math.Sqrt(float64(r*r + i*i)))
		}
	}
	n := m.enc[0].apply(s.mag[:], frames, s.zp[:], s.a[:])
	n = m.enc[1].apply(s.a[:], n, s.zp[:], s.b[:])
	n = m.enc[2].apply(s.b[:], n, s.zp[:], s.a[:])
	m.enc[3].apply(s.a[:], n, s.zp[:], out) // n is 1 here, so out is exactly hidden long
}

func sigmoid(x float32) float32 { return 1 / (1 + float32(math.Exp(float64(-x)))) }

func tanh(x float32) float32 { return float32(math.Tanh(float64(x))) }

// step advances the LSTM by one encoded chunk and returns the speech probability.
func (m *silero) step(x, h, c, g []float32) float32 {
	for r := 0; r < 4*hidden; r++ {
		wi := m.wih[r*hidden : (r+1)*hidden]
		wh := m.whh[r*hidden : (r+1)*hidden]
		s := m.bias[r]
		for j := range hidden {
			s += wi[j]*x[j] + wh[j]*h[j]
		}
		g[r] = s
	}
	for j := range hidden {
		i, f := sigmoid(g[j]), sigmoid(g[hidden+j])
		gg, o := tanh(g[2*hidden+j]), sigmoid(g[3*hidden+j])
		c[j] = f*c[j] + i*gg
		h[j] = o * tanh(c[j])
	}
	s := m.outB
	for j, v := range h {
		s += m.outW[j] * max(v, 0)
	}
	return sigmoid(s)
}

// stepProbs returns Silero's speech probability for every 512-sample step of
// 16 kHz audio; a short last step is padded with silence. The convolutions
// run in parallel blocks; only the LSTM, which carries state, runs in order.
func stepProbs(pcm []int16) ([]float32, error) {
	m, err := loadModel()
	if err != nil {
		return nil, err
	}
	steps := (len(pcm) + chunk - 1) / chunk
	probs := make([]float32, steps)
	const blockSteps = 256
	blocks := (steps + blockSteps - 1) / blockSteps
	workers := runtime.GOMAXPROCS(0)

	type block struct {
		feats []float32
		done  chan struct{}
	}
	pending := make([]block, blocks)
	for i := range pending {
		pending[i].done = make(chan struct{})
	}
	// Bounds the blocks encoded but not yet consumed, so memory stays flat
	// whatever the length of the film.
	slots := make(chan struct{}, 2*workers)
	go func() {
		for bi := range blocks {
			slots <- struct{}{}
			go func(bi int) {
				var s scratch
				x := make([]float32, window)
				first := bi * blockSteps
				n := min(blockSteps, steps-first)
				feats := make([]float32, n*hidden)
				for k := range n {
					start := (first+k)*chunk - overlap
					for j := range x {
						v := float32(0)
						if p := start + j; p >= 0 && p < len(pcm) {
							v = float32(pcm[p]) / 32768
						}
						x[j] = v
					}
					m.encode(x, &s, feats[k*hidden:(k+1)*hidden])
				}
				pending[bi].feats = feats
				close(pending[bi].done)
			}(bi)
		}
	}()

	h := make([]float32, hidden)
	c := make([]float32, hidden)
	g := make([]float32, 4*hidden)
	for bi := range pending {
		<-pending[bi].done
		feats := pending[bi].feats
		for k := 0; k < len(feats)/hidden; k++ {
			probs[bi*blockSteps+k] = m.step(feats[k*hidden:(k+1)*hidden], h, c, g)
		}
		pending[bi].feats = nil
		<-slots
	}
	return probs, nil
}

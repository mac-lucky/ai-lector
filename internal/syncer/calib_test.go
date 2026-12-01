package syncer

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mac-lucky/ai-lektor/internal/subs"
	"github.com/mac-lucky/ai-lektor/internal/vad"
)

// Calibration on real episodes, which a public repo cannot ship. Set
// AILEKTOR_CALIB to a directory of 16 kHz mono WAVs (ffmpeg -i <video> -map
// 0:a:0 -ac 1 -ar 16000 <stem>.wav), each with its Polish subtitle beside it
// as <stem>*.pl.srt (and optionally the English one as <stem>*.en.srt), and
// run with -v to see the table. Every subtitle is also tried against every
// other fixture's audio, and the library subtitle is shifted, rescaled and
// cut to check that the result comes back to the same place.
func calibFixtures(t *testing.T) (dir string, wavs []string) {
	dir = os.Getenv("AILEKTOR_CALIB")
	if dir == "" {
		t.Skip("AILEKTOR_CALIB is not set")
	}
	wavs, _ = filepath.Glob(filepath.Join(dir, "*.wav"))
	wavs = slices.DeleteFunc(wavs, func(w string) bool { return strings.HasSuffix(w, ".part.wav") })
	if len(wavs) == 0 {
		t.Skip("no WAVs in AILEKTOR_CALIB")
	}
	return dir, wavs
}

var timing = regexp.MustCompile(`(\d+):(\d+):(\d+)[,.](\d+)\s*-->\s*(\d+):(\d+):(\d+)[,.](\d+)`)

// readSRT reads only the timings; the text is the cue's index, so aligned
// cues can be matched back to the originals.
func readSRT(t *testing.T, path string) []subs.Cue {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cues []subs.Cue
	for _, m := range timing.FindAllStringSubmatch(string(b), -1) {
		v := make([]float64, 8)
		for i := range v {
			v[i], _ = strconv.ParseFloat(m[i+1], 64)
		}
		cues = append(cues, subs.Cue{
			Start: v[0]*3600 + v[1]*60 + v[2] + v[3]/1000,
			End:   v[4]*3600 + v[5]*60 + v[6] + v[7]/1000,
		})
	}
	slices.SortFunc(cues, func(a, b subs.Cue) int { return cmp.Compare(a.Start, b.Start) })
	for i := range cues {
		cues[i].Text = strconv.Itoa(i)
	}
	return cues
}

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

var (
	maskCache   = map[string][]bool{}
	maskCacheMu sync.Mutex
)

func calibMask(t *testing.T, wav string) []bool {
	maskCacheMu.Lock()
	defer maskCacheMu.Unlock()
	if m, ok := maskCache[wav]; ok {
		return m
	}
	m, err := vad.SpeechMask(readWAV(t, wav))
	if err != nil {
		t.Fatal(err)
	}
	maskCache[wav] = m
	return m
}

func subtitleFor(t *testing.T, wav string) []subs.Cue {
	stem := strings.TrimSuffix(filepath.Base(wav), ".wav")
	srts, _ := filepath.Glob(filepath.Join(filepath.Dir(wav), glob(stem)+"*.pl.srt"))
	if len(srts) == 0 {
		t.Fatalf("no .pl.srt for %s", stem)
	}
	return readSRT(t, srts[0])
}

func glob(s string) string {
	return strings.NewReplacer("[", "\\[", "]", "\\]", "*", "\\*", "?", "\\?").Replace(s)
}

// timingError is the median distance, in seconds, between aligned cue starts
// and the reference cues with the same text.
func timingError(aligned, ref []subs.Cue) float64 {
	at := map[string]float64{}
	for _, c := range ref {
		at[c.Text] = c.Start
	}
	var d []float64
	for _, c := range aligned {
		if r, ok := at[c.Text]; ok {
			d = append(d, math.Abs(c.Start-r))
		}
	}
	if len(d) == 0 {
		return math.NaN()
	}
	return median(d)
}

// cut removes [at, at+length) from the timeline the cues were made for, as a
// subtitle made for a cut that lacks a scene the video has: cues after it
// come early by length.
func cut(cues []subs.Cue, at, length float64) []subs.Cue {
	return transform(cues, func(x float64) float64 {
		if x >= at {
			return x - length
		}
		return x
	})
}

// calibMin is the MinSyncScore the table marks as accepted.
const calibMin = 1.5

func TestCalibration(t *testing.T) {
	_, wavs := calibFixtures(t)
	// before is Measure of the cues as given.
	row := func(name, kase string, before float64, r Report, err string) {
		t.Logf("%-24s %-20s %6.2f %6.2f %5.2f %-3s %8.2f %6.4f %3d %4d %-9s %5s %s", name, kase,
			before, r.Score, r.Agreement, yes(Acceptable(r, calibMin)), r.Offset, r.Scale, r.Pieces, r.Dropped, r.Method, err, r.Details)
	}
	t.Logf("%-24s %-20s %6s %6s %5s %-3s %8s %6s %3s %4s %-9s %5s", "file", "case", "before", "score", "agree", "ok", "offset", "scale", "pcs", "drop", "method", "err")
	for _, wav := range wavs {
		name := strings.TrimSuffix(filepath.Base(wav), ".wav")
		name = name[:min(len(name), 24)]
		mask := calibMask(t, wav)
		orig := subtitleFor(t, wav)

		// The library subtitle as it is; err is how far Align moved it.
		ref, r := Align(orig, mask)
		origBefore := Measure(orig, mask)
		row(name, "as in library", origBefore, r, fmt.Sprintf("%.2f", timingError(ref, orig)))
		accepted := Acceptable(r, calibMin)

		stem := strings.TrimSuffix(filepath.Base(wav), ".wav")
		if en, _ := filepath.Glob(filepath.Join(filepath.Dir(wav), glob(stem)+"*.en.srt")); len(en) > 0 {
			enCues := readSRT(t, en[0])
			enAligned, re := Align(enCues, mask)
			row(name, "English subtitle", Measure(enCues, mask), re, "-")
			if Acceptable(re, calibMin) {
				via, r := AlignTo(orig, enAligned, mask)
				row(name, "via English", origBefore, r, fmt.Sprintf("%.2f", timingError(via, orig)))
			}
		}

		// Damaged copies; err is the distance from the library alignment.
		mid := orig[len(orig)/2].Start
		cases := []struct {
			name string
			cues []subs.Cue
		}{
			{"+0.5 s", transform(orig, func(x float64) float64 { return x + 0.5 })},
			{"+1 s", transform(orig, func(x float64) float64 { return x + 1 })},
			{"-2 s", transform(orig, func(x float64) float64 { return x - 2 })},
			{"+37 s", transform(orig, func(x float64) float64 { return x + 37 })},
			{"x 25/23.976", transform(orig, func(x float64) float64 { return x * 25 / 23.976 })},
			{"drift 0..+2 s", transform(orig, func(x float64) float64 { return x + 2*x/orig[len(orig)-1].End })},
			{"cut 20 s at middle", cut(orig, mid, 20)},
		}
		for _, c := range cases {
			aligned, r := Align(c.cues, mask)
			e := timingError(aligned, ref)
			row(name, c.name, Measure(c.cues, mask), r, fmt.Sprintf("%.2f", e))
			if accepted && (!Acceptable(r, calibMin) || e > 0.3) {
				t.Errorf("%s, %s: score %.2f, %.2f s from the library alignment", name, c.name, r.Score, e)
			}
		}

		// Every other fixture's subtitle: never acceptable.
		for _, other := range wavs {
			if other == wav {
				continue
			}
			o := strings.TrimSuffix(filepath.Base(other), ".wav")
			wrong := subtitleFor(t, other)
			_, r := Align(wrong, mask)
			row(name, "wrong: "+o[:min(len(o), 13)], Measure(wrong, mask), r, "-")
			if Acceptable(r, calibMin) {
				t.Errorf("%s accepted the subtitle of %s", name, o)
			}
		}
	}
}

func yes(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func pct(a, b int) string { return fmt.Sprintf("%.0f%%", 100*float64(a)/float64(max(b, 1))) }

func TestCalibSpeechShare(t *testing.T) {
	_, wavs := calibFixtures(t)
	for _, wav := range wavs {
		mask := calibMask(t, wav)
		cues := subtitleFor(t, wav)
		var in, inN, out, outN int
		covered := make([]bool, len(mask))
		for _, c := range cues {
			for f := int(c.Start * vad.Hz); f < int(c.End*vad.Hz) && f < len(mask); f++ {
				covered[max(f, 0)] = true
			}
		}
		for i, m := range mask {
			if covered[i] {
				inN++
				if m {
					in++
				}
			} else {
				outN++
				if m {
					out++
				}
			}
		}
		t.Logf("%s: speech %s inside cues, %s outside", filepath.Base(wav), pct(in, inN), pct(out, outN))
	}
}

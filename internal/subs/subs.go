// Package subs parses SRT subtitles, cleans them for reading aloud, and
// rejects files whose timing cannot be right.
//
// The cleanup rules come from reading real Polish subtitles in the library: ads
// from subtitle sites, markup, MPL2 italics, dialogue dashes, caption markers
// copied from English, and lyrics are all things a lektor must not say.
package subs

import (
	"cmp"
	"fmt"
	"html"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Cue is one subtitle: seconds from the start of the video and its text.
type Cue struct {
	Start float64
	End   float64
	Text  string
}

// Go's \s, \w and \W are ASCII-only. Polish subtitles carry NBSPs and
// diacritics, so patterns written with them get the Unicode classes instead.
var unicodeClasses = strings.NewReplacer(
	`\s`, `[\t-\r\x{1c}-\x{1f}\x{85}\p{Z}]`,
	`\w`, `[\p{L}\p{N}_]`,
	`\W`, `[^\p{L}\p{N}_]`,
)

// re compiles a pattern whose \s, \w and \W (outside brackets) are Unicode-aware.
func re(pattern string) *regexp.Regexp {
	return regexp.MustCompile(unicodeClasses.Replace(pattern))
}

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' }

var (
	timestamp = regexp.MustCompile(`(\d+):(\d\d):(\d\d)[,.](\d{1,3})\s*-->\s*(\d+):(\d\d):(\d\d)[,.](\d{1,3})`)
	blankLine = re(`\r?\n\s*\r?\n`)
)

// Decode returns UTF-8 text, falling back to Windows-1250 (the old Polish
// subtitle default) when the bytes are not valid UTF-8. A UTF-8 BOM is dropped.
func Decode(data []byte) string {
	if utf8.Valid(data) {
		return strings.TrimPrefix(string(data), "\uFEFF")
	}
	var b strings.Builder
	b.Grow(len(data) * 2)
	for _, c := range data {
		if c < 0x80 {
			b.WriteByte(c)
		} else {
			b.WriteRune(cp1250[c-0x80])
		}
	}
	return b.String()
}

// cp1250 maps bytes 0x80-0xFF of Windows-1250; the five unassigned ones
// decode to U+FFFD.
var cp1250 = [128]rune{
	0x20AC, 0xFFFD, 0x201A, 0xFFFD, 0x201E, 0x2026, 0x2020, 0x2021,
	0xFFFD, 0x2030, 0x0160, 0x2039, 0x015A, 0x0164, 0x017D, 0x0179,
	0xFFFD, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0xFFFD, 0x2122, 0x0161, 0x203A, 0x015B, 0x0165, 0x017E, 0x017A,
	0x00A0, 0x02C7, 0x02D8, 0x0141, 0x00A4, 0x0104, 0x00A6, 0x00A7,
	0x00A8, 0x00A9, 0x015E, 0x00AB, 0x00AC, 0x00AD, 0x00AE, 0x017B,
	0x00B0, 0x00B1, 0x02DB, 0x0142, 0x00B4, 0x00B5, 0x00B6, 0x00B7,
	0x00B8, 0x0105, 0x015F, 0x00BB, 0x013D, 0x02DD, 0x013E, 0x017C,
	0x0154, 0x00C1, 0x00C2, 0x0102, 0x00C4, 0x0139, 0x0106, 0x00C7,
	0x010C, 0x00C9, 0x0118, 0x00CB, 0x011A, 0x00CD, 0x00CE, 0x010E,
	0x0110, 0x0143, 0x0147, 0x00D3, 0x00D4, 0x0150, 0x00D6, 0x00D7,
	0x0158, 0x016E, 0x00DA, 0x0170, 0x00DC, 0x00DD, 0x0162, 0x00DF,
	0x0155, 0x00E1, 0x00E2, 0x0103, 0x00E4, 0x013A, 0x0107, 0x00E7,
	0x010D, 0x00E9, 0x0119, 0x00EB, 0x011B, 0x00ED, 0x00EE, 0x010F,
	0x0111, 0x0144, 0x0148, 0x00F3, 0x00F4, 0x0151, 0x00F6, 0x00F7,
	0x0159, 0x016F, 0x00FA, 0x0171, 0x00FC, 0x00FD, 0x0163, 0x02D9,
}

// ParseSRT reads every timed block, sorted by start.
func ParseSRT(data []byte) []Cue {
	var cues []Cue
	for _, block := range blankLine.Split(Decode(data), -1) {
		m := timestamp.FindStringSubmatchIndex(block)
		if m == nil {
			continue
		}
		body := strings.Trim(block[m[1]:], "\r\n")
		cues = append(cues, Cue{
			Start: seconds(block, m[2:10]),
			End:   seconds(block, m[10:18]),
			Text:  strings.ReplaceAll(body, "\r", ""),
		})
	}
	slices.SortStableFunc(cues, func(a, b Cue) int { return cmp.Compare(a.Start, b.Start) })
	return cues
}

// seconds reads h, m, s, ms from four submatch index pairs; "5" ms is 500.
func seconds(block string, idx []int) float64 {
	part := func(n int) int {
		v, _ := strconv.Atoi(block[idx[2*n]:idx[2*n+1]])
		return v
	}
	ms := block[idx[6]:idx[7]]
	frac, _ := strconv.Atoi(ms + strings.Repeat("0", 3-len(ms)))
	return float64(part(0)*3600+part(1)*60+part(2)) + float64(frac)/1000
}

// Cues that advertise a subtitle site or credit the people who made the file.
// A list of known names on purpose: matching any URL would also cut dialogue
// such as "Razem z pets.com, Blockbuster i Askjeeve." A credit prefix counts
// at the start of a line and before a colon: "Tłumaczenie i napisy: ...".
var ad = re(`(?im)napiprojekt|napisy24|napisy\.info|napisy\.org|opensubtitles|grupa\s*hatak|` +
	`hatak\.pl|pro(?:ject)?\s*haven|playships|joinnow|kinomania|addic7ed|subscene|podnapisi|` +
	`vodeon|subs?\s*team|grupanoblesse|nadz[oó]r\s+kreatywny\s+nad\s+t[łl]umaczeniem|` +
	`dopasowane\s+do\s+twojej\s+wersji|subtitles\s+(?:by|downloaded)|ripped\s+by|` +
	`synchro\s+by|sync(?:ed)?(?:\s+(?:and|&)|,)\s+correct|` +
	`^\s*` + credit + `(?:\s+i\s+` + credit + `|\s+napis[oó]w)*\s*:|` +
	`#\s*subtitles translated with|[\p{L}\p{N}_.+-]+@[\p{L}\p{N}_-]+\.[\p{L}\p{N}_.]+`)

// #nosec G101 -- words that start a subtitle credit line, not a credential
const credit = `(?:napisy|t[łl]umaczenie|przek[łl]ad|synchro(?:nizacja)?|korekta|dopasowanie|wsp[oó][łl]praca)`

var (
	tag         = re(`<[^>]*>|\{[^}]*\}`)
	hearing     = re(`\[[^\]]*\]|\(\s*[A-ZĄĆĘŁŃÓŚŹŻ][A-ZĄĆĘŁŃÓŚŹŻ .,!?-]{2,}\)`)
	music       = re(`[\x{266A}\x{266B}\x{266C}#]`)
	speakerMark = re(`^\s*(?:>>+|>\s)\s*`)
	mpl2Italic  = re(`^\s*/\s*`)
	dashTurn    = re(`^\s*[-\x{2013}\x{2014}]\s*`)
	quotes      = re(`["\x{201E}\x{201D}\x{201C}\x{AB}\x{BB}]`)
	spaces      = re(`\s+`)
	leadingDots = re(`^\.\.\.\s*`)
	// A filler must end a word. Go's \b would take the "Um" off "Umówmy",
	// so the character after it is matched instead.
	filler     = re(`(?i)^(um+|uh+|uhm+|hmm+|mm+-?hm+|mhm+|erm+)(?:\W|$)`)
	fillerTail = re(`^[,.!?]*\s*`)
)

var acronyms = map[string]bool{
	"FBI": true, "CIA": true, "USA": true, "NASA": true, "BMW": true, "RTV": true, "BSP": true,
	"DNA": true, "SMS": true, "TV": true, "OK": true, "PR": true, "UFO": true, "NBA": true,
	"NFL": true, "BBC": true, "CNN": true, "SOS": true, "VIP": true,
}

// wordOnly drops everything but letters, digits and underscores.
func wordOnly(s string) string {
	return strings.Map(func(r rune) rune {
		if isWord(r) {
			return r
		}
		return -1
	}, s)
}

func sentenceCase(line string) string {
	words := strings.Split(line, " ")
	for i, w := range words {
		if !acronyms[wordOnly(w)] {
			words[i] = strings.ToLower(w)
		}
	}
	joined := strings.Join(words, " ")
	_, size := utf8.DecodeRuneInString(joined)
	return strings.ToUpper(joined[:size]) + joined[size:]
}

func isShouting(line string) bool {
	letters, upper := 0, true
	for _, r := range line {
		if unicode.IsLetter(r) {
			letters++
			upper = upper && unicode.IsUpper(r)
		}
	}
	if letters < 3 {
		return false
	}
	onlyAcronyms := true
	for _, w := range strings.Fields(line) {
		if w = wordOnly(w); w != "" && !acronyms[w] {
			onlyAcronyms = false
			break
		}
	}
	return !onlyAcronyms && upper
}

func dropFiller(line string) string {
	m := filler.FindStringSubmatchIndex(line)
	if m == nil {
		return line
	}
	rest := line[m[3]:]
	return rest[len(fillerTail.FindString(rest)):]
}

// dropStutters turns "t-t-t-tak" into "tak". It is \b(\w)(?:-\1)*-(?=\1\w)
// written out, since RE2 has neither backreferences nor lookahead.
func dropStutters(line string) string {
	r := []rune(line)
	var b strings.Builder
	for i := 0; i < len(r); {
		if n := stutterAt(r, i); n > 0 {
			i += n
			continue
		}
		b.WriteRune(r[i])
		i++
	}
	return b.String()
}

// stutterAt returns how many runes of a stutter start at r[i], or 0.
func stutterAt(r []rune, i int) int {
	if !isWord(r[i]) || (i > 0 && isWord(r[i-1])) {
		return 0
	}
	j := i + 1
	for j+1 < len(r) && r[j] == '-' && strings.EqualFold(string(r[j+1]), string(r[i])) {
		j += 2
	}
	// r[j-1] is the last repeat of the letter; the word goes on from there.
	if j == i+1 || j >= len(r) || !isWord(r[j]) {
		return 0
	}
	return j - 1 - i
}

func hasWord(s string) bool { return strings.ContainsFunc(s, isWord) }

// CleanText returns the words a lektor reads for one cue, or "" when there is
// nothing to read (ads, credits, lyrics, sound descriptions).
func CleanText(text string) string {
	if ad.MatchString(text) {
		return ""
	}
	// Unescape first: some files carry their tags HTML-escaped (&lt;i&gt;).
	text = tag.ReplaceAllString(html.UnescapeString(text), "")
	var turns []string
	for _, raw := range strings.Split(text, "\n") {
		line := speakerMark.ReplaceAllString(mpl2Italic.ReplaceAllString(raw, ""), "")
		if music.MatchString(line) {
			continue
		}
		line = hearing.ReplaceAllString(line, "")
		newTurn := dashTurn.MatchString(line)
		line = strings.TrimSpace(dashTurn.ReplaceAllString(line, ""))
		line = dropStutters(dropFiller(line))
		line = strings.ReplaceAll(quotes.ReplaceAllString(line, ""), "\u2026", "...")
		line = strings.Trim(spaces.ReplaceAllString(line, " "), " ,")
		if !hasWord(line) {
			continue
		}
		if isShouting(line) {
			line = sentenceCase(line)
		}
		if len(turns) > 0 && !newTurn {
			turns[len(turns)-1] += " " + line
		} else {
			turns = append(turns, line)
		}
	}
	// A dialogue cue reads as separate sentences, so each turn ends in a stop.
	for i, turn := range turns {
		turn = leadingDots.ReplaceAllString(turn, "")
		if len(turns) > 1 && !strings.ContainsAny(turn[len(turn)-1:], ".!?") {
			turn += "."
		}
		turns[i] = turn
	}
	return strings.Join(turns, " ")
}

const (
	mergeGap  = 1.0 // seconds between two cues of one sentence
	maxMerged = 9.0 // longest merged cue, in seconds
)

func endsSentence(text string) bool {
	return text != "" && strings.ContainsAny(text[len(text)-1:], ".!?:)]")
}

func startsLower(text string) bool {
	r, _ := utf8.DecodeRuneInString(text)
	return unicode.IsLower(r)
}

// Clean cleans every cue, drops empty ones and rejoins sentences split across cues.
func Clean(cues []Cue) []Cue {
	var merged []Cue
	for _, c := range cues {
		if c.Text = CleanText(c.Text); c.Text == "" {
			continue
		}
		if n := len(merged); n > 0 {
			prev := &merged[n-1]
			if !endsSentence(prev.Text) && startsLower(c.Text) &&
				c.Start-prev.End <= mergeGap && c.End-prev.Start <= maxMerged {
				prev.End = c.End
				prev.Text += " " + c.Text
				continue
			}
		}
		merged = append(merged, c)
	}
	return merged
}

// maxOverrun is the share of cues that may start after the video ends and
// still be dropped instead of failing the file: a broadcast subtitle with a
// making-of segment the release cut (Blue Planet II's Diaries, 18 to 28% of
// the lines), a credits song. A file stretched ten times over has most of its
// cues there.
const maxOverrun = 1.0 / 3

// Overrun drops the cues that start after the video ends, when they are at
// most maxOverrun of the file, and says how many it dropped. A file from a
// longer cut then still has to pass the sync, which tells it apart.
func Overrun(cues []Cue, duration float64) ([]Cue, int) {
	if duration <= 0 {
		return cues, 0
	}
	kept := make([]Cue, 0, len(cues))
	for _, c := range cues {
		if c.Start < duration {
			kept = append(kept, c)
		}
	}
	dropped := len(cues) - len(kept)
	if dropped == 0 || float64(dropped) > maxOverrun*float64(len(cues)) {
		return cues, 0
	}
	return kept, dropped
}

// Problem says why a subtitle file cannot be voiced as it is, or "".
// duration is the video length in seconds (0 when unknown).
func Problem(cues []Cue, duration float64) string {
	if len(cues) < 10 {
		return "too few cues"
	}
	last := cues[len(cues)-1].End
	if duration > 0 && last > duration+30 {
		return fmt.Sprintf("cues run %.0fs past the end of the video", last-duration)
	}
	if duration > 0 && last < duration*0.5 {
		return "cues stop before half of the video"
	}
	// Lengths are compared rounded to 10 ms, as text so equal ones match exactly.
	counts := map[string]int{}
	top := ""
	for _, c := range cues {
		l := strconv.FormatFloat(c.End-c.Start, 'f', 2, 64)
		counts[l]++
		if counts[l] > counts[top] {
			top = l
		}
	}
	if len(cues) > 50 && float64(counts[top])/float64(len(cues)) > 0.8 {
		return fmt.Sprintf("%d of %d cues last exactly %ss", counts[top], len(cues), top)
	}
	return ""
}

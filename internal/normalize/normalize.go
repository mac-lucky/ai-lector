// Package normalize turns subtitle text into text a TTS voice reads correctly.
//
// Two layers. The rules below are cheap and always run: symbols, abbreviations
// and digit grouping that TTS engines misread. Polish numerals need the right
// grammatical case ("Nie mam 12 lat" is "dwunastu"), which no rule gets right,
// so an optional LLM pass rewrites whole batches of cues, and also shortens the
// ones that cannot fit their slot.
package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mac-lucky/ai-lektor/internal/lang"
)

// Go's \s is ASCII-only; subtitles carry NBSPs, so patterns get the Unicode class.
func re(pattern string) *regexp.Regexp {
	return regexp.MustCompile(strings.ReplaceAll(pattern, `\s`, `[\t-\r\x{1c}-\x{1f}\x{85}\p{Z}]`))
}

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' }

func isDigit(r rune) bool { return r >= '0' && r <= '9' }

// boundary is a Unicode \b at byte offset i. Go's \b knows only ASCII letters,
// so "wędrówka" would have a word "dr" in it.
func boundary(s string, i int) bool {
	before, after := false, false
	if i > 0 {
		r, _ := utf8.DecodeLastRuneInString(s[:i])
		before = isWord(r)
	}
	if i < len(s) {
		r, _ := utf8.DecodeRuneInString(s[i:])
		after = isWord(r)
	}
	return before != after
}

// A rewrite is one regexp substitution. keep, when set, vets each match for
// the word boundaries the pattern cannot express.
type rewrite struct {
	re   *regexp.Regexp
	repl string
	keep func(s string, start, end int) bool
}

func wordStart(s string, start, _ int) bool { return boundary(s, start) }

func wordEnd(s string, _, end int) bool { return boundary(s, end) }

// word wants a boundary on both sides; a trailing dot is not part of the word.
func word(s string, start, end int) bool {
	return boundary(s, start) && boundary(s, start+len(strings.TrimRight(s[start:end], ".")))
}

// beforeStop takes lowercase "ok" only before punctuation or at the end.
func beforeStop(s string, start, end int) bool {
	return boundary(s, start) && (end == len(s) || strings.ContainsRune(".,!?", rune(s[end])))
}

func (w rewrite) apply(s string) string {
	if w.keep == nil {
		return w.re.ReplaceAllString(s, w.repl)
	}
	var b strings.Builder
	last := 0
	for pos := 0; pos < len(s); {
		m := w.re.FindStringSubmatchIndex(s[pos:])
		if m == nil {
			break
		}
		for i := range m {
			if m[i] >= 0 {
				m[i] += pos
			}
		}
		if !w.keep(s, m[0], m[1]) {
			_, size := utf8.DecodeRuneInString(s[m[0]:])
			pos = m[0] + size
			continue
		}
		b.WriteString(s[last:m[0]])
		b.Write(w.re.ExpandString(nil, w.repl, s, m))
		last, pos = m[1], m[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

var symbols = []rewrite{
	{re: re(`(\d)\s*%`), repl: "${1} procent"},
	// The amount ends on a digit, so the space after it stays.
	{re: re(`\$\s*(\d(?:[\d ]*\d)?)`), repl: "${1} dolarów"},
	{re: re(`(\d)\s*\$`), repl: "${1} dolarów"},
	{re: re(`(\d)\s*\x{20AC}`), repl: "${1} euro"},
	{re: re(`\x{20AC}\s*(\d(?:[\d ]*\d)?)`), repl: "${1} euro"},
	{re: re(`\s&\s`), repl: " i "},
	{re: re(`(\d)\s*cm`), repl: "${1} centymetrów", keep: wordEnd},
	{re: re(`(\d)\s*km`), repl: "${1} kilometrów", keep: wordEnd},
	{re: re(`(\d)\s*kg`), repl: "${1} kilogramów", keep: wordEnd},
}

var abbreviations = []rewrite{
	{re: re(`dr\.?`), repl: "doktor", keep: word},
	{re: re(`mgr\.?`), repl: "magister", keep: word},
	{re: re(`prof\.`), repl: "profesor", keep: wordStart},
	{re: re(`np\.`), repl: "na przykład", keep: wordStart},
	{re: re(`itd\.`), repl: "i tak dalej", keep: wordStart},
	{re: re(`itp\.`), repl: "i tym podobne", keep: wordStart},
	{re: re(`tzn\.`), repl: "to znaczy", keep: wordStart},
	{re: re(`tj\.`), repl: "to jest", keep: wordStart},
	{re: re(`ul\.`), repl: "ulica", keep: wordStart},
	{re: re(`OK`), repl: "okej", keep: word},
	// "ok. 5 km" is "około", the Polish abbreviation; only a bare "ok" is "okej".
	{re: re(`ok\.\s*(\d)`), repl: "około ${1}", keep: wordStart},
	{re: re(`ok`), repl: "okej", keep: beforeStop},
	{re: re(`L\.A\.`), repl: "Los Angeles", keep: wordStart},
	{re: re(`USA`), repl: "u es a", keep: word},
}

var spaces = re(`\s+`)

// Rules applies the cheap, always-on rewrites to a line in language code (a
// lang.Table key, "" for the default): digit grouping, then for Polish the
// symbols and abbreviations.
//
// shortcut: symbols and abbreviations have rules only for Polish; other
// languages leave "%" or "dr." to the TTS engine. Add a table per language once one is in use.
func Rules(text, code string) string {
	text = joinThousands(text)
	if lang.Get(code).Code == "pl" {
		for _, w := range symbols {
			text = w.apply(text)
		}
		for _, w := range abbreviations {
			text = w.apply(text)
		}
	}
	return strings.TrimSpace(spaces.ReplaceAllString(text, " "))
}

// thousandsSep are the separators in "2,000", "50 000" and the same with a no-break space.
const thousandsSep = " ,\u00a0"

// joinThousands writes "2,000" and "50 000" as one number: TTS reads them as
// two. It is \b\d{1,3}(?:[ ,]\d{3})+\b by hand, since the match must back off
// to the last group that ends on a Unicode word boundary.
func joinThousands(text string) string {
	r := []rune(text)
	var b strings.Builder
	for i := 0; i < len(r); {
		if end := thousandsAt(r, i); end > 0 {
			for _, c := range r[i:end] {
				if isDigit(c) {
					b.WriteRune(c)
				}
			}
			i = end
			continue
		}
		b.WriteRune(r[i])
		i++
	}
	return b.String()
}

// thousandsAt returns where a grouped number starting at r[i] ends, or 0.
func thousandsAt(r []rune, i int) int {
	bound := func(j int) bool {
		return (j > 0 && isWord(r[j-1])) != (j < len(r) && isWord(r[j]))
	}
	if !bound(i) {
		return 0
	}
	j := i
	for j < len(r) && isDigit(r[j]) {
		j++
	}
	if j == i || j-i > 3 {
		return 0
	}
	end := 0
	for j+3 < len(r) && strings.ContainsRune(thousandsSep, r[j]) &&
		isDigit(r[j+1]) && isDigit(r[j+2]) && isDigit(r[j+3]) {
		j += 4
		if bound(j) {
			end = j
		}
	}
	return end
}

const systemPrompt = `Jesteś redaktorem tekstu dla polskiego lektora filmowego. Dostajesz listę ` +
	`kwestii z napisów jako JSON [{"i": numer, "t": tekst, "max": limit znaków lub null}].
Dla każdej kwestii zwróć tekst gotowy do przeczytania na głos:
- liczby, daty, godziny, kwoty i procenty zapisz słownie, w poprawnym przypadku gramatycznym;
- rozwiń skróty i skrótowce tak, jak czyta je polski lektor;
- obce słowa i nazwy zostaw, chyba że mają utarty polski zapis;
- nie zmieniaj sensu, nie dodawaj niczego, nie tłumacz ponownie;
- jeśli "max" nie jest null, skróć kwestię do najwyżej tylu znaków, zachowując sens (styl lektorski);
- jeśli kwestia to reklama, podpis tłumacza albo tekst piosenki, zwróć pusty tekst.
Odpowiedz wyłącznie JSON-em [{"i": numer, "t": tekst}] z tymi samymi numerami.`

// otherPrompt is systemPrompt for any language but Polish; %[1]s is its English name.
const otherPrompt = `You edit text for a %[1]s film voice-over: one narrator reading the subtitles ` +
	`over the original. You get subtitle lines as JSON [{"i": number, "t": text, "max": character limit or null}].
For each line return text ready to be read aloud in %[1]s:
- write numbers, dates, times, amounts and percentages as words, in the grammatically correct form;
- expand abbreviations and acronyms the way a %[1]s narrator reads them;
- keep foreign words and names, unless they have an established %[1]s spelling;
- do not change the meaning, add anything or translate again;
- if "max" is not null, shorten the line to at most that many characters, keeping the meaning;
- if the line is an ad, a translator credit or song lyrics, return empty text.
Answer with JSON only, [{"i": number, "t": text}], with the same numbers.`

// prompt is the system prompt for language code.
func prompt(code string) string {
	if l := lang.Get(code); l.Code != "pl" {
		return fmt.Sprintf(otherPrompt, l.Name)
	}
	return systemPrompt
}

// LLM is an OpenAI-compatible chat endpoint used to rewrite cues for reading aloud.
type LLM struct {
	URL   string // base URL, e.g. http://llm:8080/v1
	Model string
	Key   string // optional bearer token
	Batch int    // cues per request; 0 means 60
	Code  string // language voiced, a lang.Table key; "" is the default
}

// client bounds one batch; a local model can take minutes over 60 cues.
var client = &http.Client{Timeout: 5 * time.Minute}

type item struct {
	I   int    `json:"i"`
	T   string `json:"t"`
	Max *int   `json:"max"`
}

// Rewrite returns a new text for every cue. limits[i] > 0 asks for cue i to be
// shortened to at most that many characters. A batch that fails keeps the
// input texts for its cues; Rewrite itself never fails.
func (l *LLM) Rewrite(ctx context.Context, texts []string, limits []int) []string {
	result := slices.Clone(texts)
	size := l.Batch
	if size <= 0 {
		size = 60
	}
	for start := 0; start < len(texts); start += size {
		items := make([]item, 0, size)
		for i := start; i < min(start+size, len(texts)); i++ {
			it := item{I: i, T: texts[i]}
			if i < len(limits) && limits[i] > 0 {
				it.Max = &limits[i]
			}
			items = append(items, it)
		}
		answer, err := l.ask(ctx, items)
		if err != nil {
			if ctx.Err() != nil {
				return result
			}
			slog.Warn("LLM batch failed, keeping rule-based text", "cue", start, "err", err)
			// A server that cannot be reached will not answer the next batch
			// either; waiting out the connection timeout for every batch of a
			// film is minutes for nothing.
			if unreachable(err) {
				return result
			}
			continue
		}
		for i, t := range answer {
			result[i] = Rules(t, l.Code)
		}
	}
	return result
}

// marshal is json.Marshal without escaping <, > and & in the cue texts.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (l *LLM) ask(ctx context.Context, items []item) (map[int]string, error) {
	user, err := marshal(items)
	if err != nil {
		return nil, err
	}
	body, err := marshal(map[string]any{
		"model":       l.Model,
		"temperature": 0.2,
		"messages": []message{
			{Role: "system", Content: prompt(l.Code)},
			{Role: "user", Content: string(user)},
		},
	})
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(l.URL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if l.Key != "" {
		req.Header.Set("Authorization", "Bearer "+l.Key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return nil, fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	var reply struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return nil, err
	}
	if len(reply.Choices) == 0 {
		return nil, errors.New("no choices in the answer")
	}
	return parseAnswer(reply.Choices[0].Message.Content, items)
}

// The answer may come wrapped in ```json fences or prose; the list is what counts.
var jsonList = regexp.MustCompile(`(?s)\[.*\]`)

func parseAnswer(content string, items []item) (map[int]string, error) {
	list := jsonList.FindString(content)
	if list == "" {
		return nil, errors.New("no JSON list in the answer")
	}
	var objs []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(list), &objs); err != nil {
		return nil, err
	}
	out := make(map[int]string, len(objs))
	for _, o := range objs {
		i, err := cueIndex(o["i"])
		if err != nil {
			return nil, err
		}
		out[i] = cueText(o["t"])
	}
	same := len(out) == len(items)
	for _, it := range items {
		_, ok := out[it.I]
		same = same && ok
	}
	if !same {
		return nil, errors.New("the answer does not cover the same cues")
	}
	return out, nil
}

// cueIndex reads "i" as a number or a numeric string, as models give either.
func cueIndex(raw json.RawMessage) (int, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, fmt.Errorf("cue number: %w", err)
	}
	switch v := v.(type) {
	case float64:
		if v == math.Trunc(v) {
			return int(v), nil
		}
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return i, nil
		}
	}
	return 0, fmt.Errorf("bad cue number %s", raw)
}

// cueText reads "t"; missing or null is the empty text the prompt asks for ads.
func cueText(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil || len(raw) == 0 {
		return s
	}
	return string(raw)
}

// unreachable reports an error from failing to talk to the server at all
// (refused, no route, DNS, connect timeout), as opposed to a bad answer.
func unreachable(err error) bool {
	var op *net.OpError
	var dns *net.DNSError
	return errors.As(err, &op) || errors.As(err, &dns)
}

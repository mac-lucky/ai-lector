package subs

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/text/encoding/charmap"
)

// Cleanup rules, checked on lines modelled on real Polish subtitles (names made up).
func TestCleanText(t *testing.T) {
	cases := []struct{ raw, spoken string }{
		// Ads and credits from subtitle sites, and Bazarr's translator label.
		{"www.NapiProjekt.pl - nowa jakość napisów.", ""},
		{"Napisy24 - Nowy Wymiar Napisów ::. Napisy24.pl", ""},
		{"Wykorzystaj darmowy kod JOINNOW na stronie www.playships.eu", ""},
		{"Tłumaczenie: jan_kowalski", ""},
		{"# Subtitles translated with gemini-3-flash-preview #", ""},
		{"Napisy: ekipa", ""},
		{"Synchro: ktoś\nKorekta: ktoś inny", ""},
		{"Subtitles by someone", ""},
		{"Pisz na jan.kowalski@example.com", ""},
		{"Tłumaczenie i napisy:\nXYZ", ""},
		{"Tłumaczenie napisów:\nAnna Nowak", ""},
		{"user24\nKorekta i synchro: user123", ""},
		{"Nadzór kreatywny nad tłumaczeniem\nEwa Kowalczyk", ""},
		{".:: Grupa\nHatak - Hatak. Pl::.", ""},
		{"Lubię to!\nfacebook.com/ProHaven", ""},
		{"Ekipa\nfacebook.com/SomeSubTeam", ""},
		{"Oglądaj legalnie, polecaj i zarabiaj - Vodeon.pl", ""},
		{"Napisy zostały specjalnie dopasowane do Twojej wersji filmu.", ""},
		{"user1514\nsync, corrected: someone", ""},
		{"synchro by user1984", ""},
		{"Subtitles downloaded by MiniSubDownloader:\nhttp://strong-gg.info", ""},
		// A URL inside dialogue is dialogue, and so are words about subtitles.
		{"Razem z pets.com, Blockbuster i Askjeeve.", "Razem z pets.com, Blockbuster i Askjeeve."},
		{"Czytam napisy.", "Czytam napisy."},
		{"Tłumaczenie jest złe.", "Tłumaczenie jest złe."},
		{"Co jest napisane?", "Co jest napisane?"},
		{"Muszę się zsynchronizować.", "Muszę się zsynchronizować."},
		// Markup goes without gluing words together.
		{"<i>Grazie </i>za", "Grazie za"},
		{"{\\an8}Gdzie jesteś?", "Gdzie jesteś?"},
		{"&lt;i&gt;Millennium Sunrise.&lt;/i&gt;", "Millennium Sunrise."},
		// MPL2 italics and caption speaker markers.
		{"/Chcę krwi...", "Chcę krwi..."},
		{">> Gdzie on jest?", "Gdzie on jest?"},
		{">>Gdzie on jest?", "Gdzie on jest?"},
		{"> Gdzie on jest?", "Gdzie on jest?"},
		// Lyrics and sound descriptions are not read.
		{"\u266a Jingle bells \u266a", ""},
		{"[DRZWI SKRZYPIĄ]", ""},
		{"(KRZYCZY) Stój!", "Stój!"}, {"(КРИЧИТ) Стой!", "Стой!"},
		// Shouted on-screen text, but not acronyms.
		{"ZNOWU W BIBLIOTECE, WYBACZ.", "Znowu w bibliotece, wybacz."},
		{"FBI!", "FBI!"},
		{"WEZWIJ FBI!", "Wezwij FBI!"},
		// Stutters and English fillers, but not words that start like them.
		{"t-t-t-tak", "tak"},
		{"Ż-Ż-Żółw", "Żółw"},
		{"t-t", "t-t"},
		{"Um, wiesz co?", "wiesz co?"},
		{"Mm-hmm. Dobra.", "Dobra."},
		{"Umówmy się.", "Umówmy się."},
		{"Ummm", ""},
		// Typographic quotes, ellipses and no-break spaces.
		{"\u201eNicky Gnat\u201d", "Nicky Gnat"},
		{"\u2026i co?", "i co?"},
		{"Tak,\u00a0\u00a0wiem", "Tak, wiem"},
	}
	for _, c := range cases {
		if got := CleanText(c.raw); got != c.spoken {
			t.Errorf("CleanText(%q) = %q, want %q", c.raw, got, c.spoken)
		}
	}
}

func TestDialogueTurnsBecomeSentences(t *testing.T) {
	for raw, want := range map[string]string{
		"- Idziesz?\n- Nie wiem":        "Idziesz? Nie wiem.",
		"\u2013 Tak\n\u2013 Nie":        "Tak. Nie.",
		"- ...i co?\n- I nic.":          "i co? I nic.",
		"Mitch i Cam\nwzięli tabletkę.": "Mitch i Cam wzięli tabletkę.",
	} {
		if got := CleanText(raw); got != want {
			t.Errorf("CleanText(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestClean(t *testing.T) {
	cases := []struct {
		name string
		in   []Cue
		want []Cue
	}{
		{
			"sentence split across cues is merged",
			[]Cue{{10, 12, "Chodźmy, Chinatown jest"}, {12.1, 13.5, "niedaleko."}},
			[]Cue{{10, 13.5, "Chodźmy, Chinatown jest niedaleko."}},
		},
		{
			"finished sentence is not merged",
			[]Cue{{10, 12, "Albo..."}, {12.1, 13.5, "możemy iść na noże."}},
			[]Cue{{10, 12, "Albo..."}, {12.1, 13.5, "możemy iść na noże."}},
		},
		{
			"a long pause splits the sentence",
			[]Cue{{10, 12, "Chodźmy, Chinatown jest"}, {13.5, 14, "niedaleko."}},
			[]Cue{{10, 12, "Chodźmy, Chinatown jest"}, {13.5, 14, "niedaleko."}},
		},
		{
			"merged cue would be too long",
			[]Cue{{0, 5, "Chodźmy, Chinatown jest"}, {5.1, 9.5, "niedaleko."}},
			[]Cue{{0, 5, "Chodźmy, Chinatown jest"}, {5.1, 9.5, "niedaleko."}},
		},
		{
			"empty cues are dropped",
			[]Cue{{1, 2, "www.NapiProjekt.pl"}, {3, 4, "Cześć."}},
			[]Cue{{3, 4, "Cześć."}},
		},
	}
	for _, c := range cases {
		if got := Clean(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestDecode(t *testing.T) {
	cases := []struct {
		in   []byte
		want string
	}{
		{[]byte("Żółw"), "Żółw"},
		{[]byte("\xef\xbb\xbfŻółw"), "Żółw"},
		{[]byte("\xaf\xf3\xb3w \x8c\x9c\xa5\xb9 \x8f\x9f"), "Żółw ŚśĄą Źź"},
		{[]byte("\x81x"), "\ufffdx"},
	}
	for _, c := range cases {
		if got := Decode(c.in, charmap.Windows1250); got != c.want {
			t.Errorf("Decode(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// Another language's code page: Windows-1251 "Привет".
	if got := Decode([]byte("\xcf\xf0\xe8\xe2\xe5\xf2"), charmap.Windows1251); got != "Привет" {
		t.Errorf("cp1251: %q", got)
	}
}

func TestParseReadsCP1250AndSorts(t *testing.T) {
	data := []byte("2\r\n00:00:05,000 --> 00:00:06,000\r\n\xaf\xf3\xb3w\r\n\r\n" +
		"1\r\n00:00:01,000 --> 00:00:02,500\r\nCze\x9c\xe6\r\n")
	want := []Cue{{1, 2.5, "Cześć"}, {5, 6, "Żółw"}}
	if got := ParseSRT(data, charmap.Windows1250); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParseShortMillisecondsAndJunk(t *testing.T) {
	data := []byte("garbage\n\n1\n00:00:01.5 --> 00:00:02,25\nRaz\n\n2\nno timing here\n")
	want := []Cue{{1.5, 2.25, "Raz"}}
	if got := ParseSRT(data, charmap.Windows1250); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func stamp(t float64) string {
	ms := int64(math.RoundToEven(max(t, 0) * 1000))
	return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

// FormatSRT writes cues as SRT, numbered from 1: the test's way to feed
// ParseSRT hour-long times and multi-line cues.
func FormatSRT(cues []Cue) string {
	blocks := make([]string, len(cues))
	for i, c := range cues {
		blocks[i] = fmt.Sprintf("%d\n%s --> %s\n%s\n", i+1, stamp(c.Start), stamp(c.End), c.Text)
	}
	return strings.Join(blocks, "\n")
}

func TestFormatRoundTrips(t *testing.T) {
	cues := []Cue{{1.5, 2.25, "Raz"}, {3661, 3662, "Dwa\ntrzy"}}
	srt := FormatSRT(cues)
	want := "1\n00:00:01,500 --> 00:00:02,250\nRaz\n\n2\n01:01:01,000 --> 01:01:02,000\nDwa\ntrzy\n"
	if srt != want {
		t.Errorf("FormatSRT = %q, want %q", srt, want)
	}
	if got := ParseSRT([]byte(srt), charmap.Windows1250); !reflect.DeepEqual(got, cues) {
		t.Errorf("round trip: got %+v, want %+v", got, cues)
	}
}

func many(n int, length, step float64) []Cue {
	cues := make([]Cue, n)
	for i := range cues {
		cues[i] = Cue{float64(i) * step, float64(i)*step + length, "x"}
	}
	return cues
}

func TestOverrun(t *testing.T) {
	// Blue Planet II: the subtitle goes on through a making-of segment the release cut.
	diaries := make([]Cue, 100) // cues start at 0..2970 s
	for i := range diaries {
		diaries[i] = Cue{float64(i) * 30, float64(i)*30 + 1 + float64(i%5)*0.3, "x"}
	}
	kept, dropped := Overrun(diaries, 2600)
	if dropped != 13 || len(kept) != 87 || Problem(kept, 2600) != "" {
		t.Errorf("making-of: kept %d, dropped %d, problem %q", len(kept), dropped, Problem(kept, 2600))
	}
	// Ten times stretched: most cues are past the end, so the file stays as it is and fails.
	stretched := many(100, 2, 90)
	if kept, dropped := Overrun(stretched, 1800); dropped != 0 || len(kept) != 100 ||
		!strings.Contains(Problem(kept, 1800), "past the end") {
		t.Errorf("stretched: kept %d, dropped %d", len(kept), dropped)
	}
	for _, d := range []float64{0, 3000} { // unknown length; nothing past the end
		if kept, dropped := Overrun(diaries, d); dropped != 0 || len(kept) != 100 {
			t.Errorf("duration %v: kept %d, dropped %d", d, len(kept), dropped)
		}
	}
}

func TestProblem(t *testing.T) {
	uniform := make([]Cue, 100)
	for i := range uniform {
		uniform[i] = Cue{float64(i) * 11, float64(i)*11 + 10.01, "x"}
	}
	normal := make([]Cue, 400)
	for i := range normal {
		normal[i] = Cue{float64(i) * 3, float64(i)*3 + 1 + float64(i%5)*0.3, "x"}
	}
	cases := []struct {
		name     string
		cues     []Cue
		duration float64
		want     string // substring; "" means no problem
	}{
		{"too few", many(9, 2, 3), 0, "too few cues"},
		// Eat Pray Love's Polish file: timestamps about ten times too large.
		{"runs past the end", many(100, 2, 90), 1800, "past the end"},
		{"stops early", many(100, 2, 3), 1800, "before half"},
		{"uniform lengths", uniform, 1200, "100 of 100 cues last exactly 10.01s"},
		{"normal file", normal, 1250, ""},
		{"unknown duration", many(100, 2, 90), 0, "cues last exactly 2.00s"},
	}
	for _, c := range cases {
		got := Problem(c.cues, c.duration)
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s: Problem = %q, want %q", c.name, got, c.want)
		}
	}
}

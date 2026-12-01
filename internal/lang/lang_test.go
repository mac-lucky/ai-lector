package lang

import (
	"slices"
	"strings"
	"testing"
)

// TestTable: remux mode finds its own track again only through Tag, so Tag
// must be one of Codes; matching lowercases tags and titles first.
func TestTable(t *testing.T) {
	for code, l := range Table {
		if l.Code != code || l.Name == "" || l.Voice == "" || l.Charset == nil {
			t.Errorf("%s: incomplete entry %+v", code, l)
		}
		if !slices.Contains(l.Codes, l.Tag) || !slices.Contains(l.Codes, l.Code) {
			t.Errorf("%s: Codes %v lack the tag %q or the code", code, l.Codes, l.Tag)
		}
		if !strings.HasPrefix(l.Voice, l.Code+"-") {
			t.Errorf("%s: voice %s is for another language", code, l.Voice)
		}
		for _, w := range append(slices.Clone(l.Codes), l.Titles...) {
			if w != strings.ToLower(w) {
				t.Errorf("%s: %q is not lower case", code, w)
			}
		}
	}
	if Get("").Code != Default || Get("xx").Code != Default || Get("ru").Code != "ru" {
		t.Error("Get does not fall back to the default")
	}
}

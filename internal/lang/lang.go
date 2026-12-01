// Package lang describes the languages ai-lektor can voice: how a video's
// tracks and subtitle files name them, and which voice reads them.
package lang

import (
	"slices"

	"golang.org/x/text/encoding/charmap"
)

// Language is one language a lektor track can be voiced in.
type Language struct {
	Code    string           // ISO 639-1, in file names: <stem>.<Code>.srt, <stem>.<Code>.lektor.mka
	Name    string           // English name, as Radarr and Sonarr report an original language
	Tag     string           // ISO 639-2 tag written on the lektor track; must be in Codes
	Codes   []string         // track tags and sidecar name parts that mean this language, lower case
	Titles  []string         // words in an audio track's title that mark it as this language, lower case
	Voice   string           // default voice, an Azure/Edge neural voice name
	Charset *charmap.Charmap // code page of old subtitle files that are not UTF-8
}

// Default is the language voiced when LANGUAGE is not set.
const Default = "pl"

// Table holds every supported language by Code: the countries where a lektor
// (one voice reading over the original) is how foreign films are voiced.
// Each voice was checked against the free Edge service; Russian is female
// because Edge refuses ru-RU-DmitryNeural (connection reset, 2026-12).
var Table = map[string]Language{
	"pl": {"pl", "Polish", "pol", []string{"pol", "pl", "polish"}, []string{"lektor", "polski", "polish"}, "pl-PL-MarekNeural", charmap.Windows1250},
	"ru": {"ru", "Russian", "rus", []string{"rus", "ru", "russian"}, []string{"russian", "русский"}, "ru-RU-SvetlanaNeural", charmap.Windows1251},
	"uk": {"uk", "Ukrainian", "ukr", []string{"ukr", "uk", "ukrainian"}, []string{"ukrainian", "українська"}, "uk-UA-OstapNeural", charmap.Windows1251},
	"bg": {"bg", "Bulgarian", "bul", []string{"bul", "bg", "bulgarian"}, []string{"bulgarian", "български"}, "bg-BG-BorislavNeural", charmap.Windows1251},
	"lt": {"lt", "Lithuanian", "lit", []string{"lit", "lt", "lithuanian"}, []string{"lithuanian", "lietuvių"}, "lt-LT-LeonasNeural", charmap.Windows1257},
	"lv": {"lv", "Latvian", "lav", []string{"lav", "lv", "latvian"}, []string{"latvian", "latviešu"}, "lv-LV-NilsNeural", charmap.Windows1257},
}

// Codes lists the keys of Table, sorted.
func Codes() []string {
	out := make([]string, 0, len(Table))
	for c := range Table {
		out = append(out, c)
	}
	slices.Sort(out)
	return out
}

// Get returns the language for code, or the default one for "" or an unknown
// code (config validates LANGUAGE, so only a zero Config gets here that way).
func Get(code string) Language {
	if l, ok := Table[code]; ok {
		return l
	}
	return Table[Default]
}

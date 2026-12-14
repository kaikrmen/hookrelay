package httpapi

import (
	"maps"
	"regexp"
	"slices"
	"testing"
)

func TestBothLanguagesHaveTheSameTexts(t *testing.T) {
	english, spanish := pageTexts["en"], pageTexts["es"]
	if got, want := sortedKeys(spanish.T), sortedKeys(english.T); !slices.Equal(got, want) {
		t.Errorf("texts differ:\n%v\n%v", got, want)
	}
	if got, want := sortedKeys(spanish.Messages), sortedKeys(english.Messages); !slices.Equal(got, want) {
		t.Errorf("messages differ:\n%v\n%v", got, want)
	}

	placeholder := regexp.MustCompile(`%d`)
	for name, text := range english.T {
		translated, _ := spanish.T[name].(string)
		if translated == "" {
			t.Errorf("%s is empty in Spanish", name)
		}
		if len(placeholder.FindAllString(text.(string), -1)) != len(placeholder.FindAllString(translated, -1)) {
			t.Errorf("%s: the languages expect different numbers", name)
		}
	}
	known := regexp.MustCompile(`\{(\w+)\}`)
	for _, language := range []texts{english, spanish} {
		for name, message := range language.Messages {
			for _, found := range known.FindAllStringSubmatch(message, -1) {
				if !slices.Contains([]string{"event", "Event", "receiver", "number", "result", "wait"}, found[1]) {
					t.Errorf("%s uses the unknown value %s", name, found[0])
				}
			}
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

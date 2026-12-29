package authheader

import "testing"

func TestBearer(t *testing.T) {
	for header, want := range map[string]string{
		"Bearer abc":       "abc",
		"bearer abc":       "abc",
		"BEARER\tabc":      "abc",
		"  Bearer \t abc ": "abc",
		"Bearer\vabc":      "abc",
		"Bearer\xa0abc":    "abc",
		"Bearer":           "",
		"Bearer   ":        "",
		"Bearerabc":        "",
		"Basic abc":        "",
		"":                 "",
	} {
		if got := Bearer(header); got != want {
			t.Errorf("Bearer(%q) = %q, want %q", header, got, want)
		}
	}
}

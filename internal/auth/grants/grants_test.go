package grants

import "testing"

func TestIsTokenExchangeNamesBothSpellingsAndNothingElse(t *testing.T) {
	for grant, want := range map[string]bool{
		TokenExchange:          true,
		TokenExchangeURN:       true,
		"":                     false,
		"password":             false,
		"refresh_token":        false,
		"Token_Exchange":       false,
		TokenExchangeURN + "x": false,
	} {
		if got := IsTokenExchange(grant); got != want {
			t.Errorf("IsTokenExchange(%q) = %v, want %v", grant, got, want)
		}
	}
}

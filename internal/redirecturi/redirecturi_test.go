package redirecturi

import "testing"

func TestValidate(t *testing.T) {
	for uri, ok := range map[string]bool{
		"https://app.example/cb":      true,
		"myapp://callback":            true,
		"http://localhost:3000/cb":    true,
		"http://127.0.0.1/cb":         true,
		"http://[::1]:8080/cb":        true,
		"HTTPS://app.example/cb":      true,
		"":                            false,
		"/relative":                   false,
		"http://evil.example/cb":      false,
		"HTTP://evil/cb":              false,
		"Http://evil.example/cb":      false,
		"about:blank":                 false,
		"about://blank":               false,
		"blob:x":                      false,
		"blob://x":                    false,
		"JavaScript://x/%0aalert(1)":  false,
		"data://x":                    false,
		"file://host/etc/passwd":      false,
		"vbscript://x":                false,
		"https://app.example/cb#frag": false,
		"https://app.example/\x7f":    false,
		"https://%zz/cb":              false,
	} {
		if err := Validate(uri); (err == nil) != ok {
			t.Errorf("Validate(%q) = %v, want ok=%v", uri, err, ok)
		}
	}
}

// A client that introduces itself (dynamic registration, a metadata document) gets the stricter rule:
// https, or http on a loopback host. Private-use schemes stay available to registered clients.
func TestValidateSelfRegistered(t *testing.T) {
	for uri, ok := range map[string]bool{
		"https://app.example/cb":   true,
		"HTTPS://app.example/cb":   true,
		"http://localhost:3000/cb": true,
		"http://127.0.0.1/cb":      true,
		"http://[::1]:8080/cb":     true,
		"myapp://callback":         false,
		"ftp://app.example/cb":     false,
		"http://evil.example/cb":   false,
		"javascript://x/%0aalert":  false,
		"https://app.example/#f":   false,
		"":                         false,
	} {
		if err := ValidateSelfRegistered(uri); (err == nil) != ok {
			t.Errorf("ValidateSelfRegistered(%q) = %v, want ok=%v", uri, err, ok)
		}
	}
}

func TestMatchesLoopbackAllowsAnyPort(t *testing.T) {
	cases := []struct {
		registered, requested string
		ok                    bool
	}{
		{"https://app.example/cb", "https://app.example/cb", true},
		{"https://app.example/cb", "https://app.example:8443/cb", false},
		{"http://127.0.0.1/callback", "http://127.0.0.1:65010/callback", true},
		{"http://127.0.0.1:33418/cb", "http://127.0.0.1:51234/cb", true},
		{"http://localhost/callback", "http://localhost:4000/callback", true},
		{"http://[::1]:3000/cb", "http://[::1]:4000/cb", true},
		{"http://127.0.0.1/callback", "http://localhost:65010/callback", false},
		{"http://127.0.0.1/callback", "http://127.0.0.1:65010/callback/", false},
		{"http://127.0.0.1/callback", "http://127.0.0.1:65010/other", false},
		{"http://127.0.0.1/callback?x=1", "http://127.0.0.1:65010/callback?x=2", false},
		{"https://127.0.0.1/callback", "http://127.0.0.1:65010/callback", false},
	}
	for _, c := range cases {
		if got := Matches(c.registered, c.requested); got != c.ok {
			t.Errorf("Matches(%q, %q) = %v, want %v", c.registered, c.requested, got, c.ok)
		}
	}
}

func TestRulesRefuseSeparatorsAndControlCharacters(t *testing.T) {
	for _, uri := range []string{
		"https://app.example/a,b",
		"https://app.example/cb?x=1,2",
		"https://app.example/cb,myapp://callback",
		"https://app.example/a b",
		" https://app.example/cb",
		"https://app.example/cb ",
		"https://app.example/a\tb",
		"https://app.example/a\u00a0b",
		"https://app.example/a\u0085b",
	} {
		if Validate(uri) == nil || ValidateSelfRegistered(uri) == nil {
			t.Errorf("%q was accepted", uri)
		}
	}
}

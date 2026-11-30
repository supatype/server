package origins

import "testing"

func TestOrigin(t *testing.T) {
	cases := map[string]string{
		"https://App.Example:443/mcp/v1": "https://app.example",
		"http://app.example:80":          "http://app.example",
		"https://app.example/":           "https://app.example",
		"https://app.example:8443":       "https://app.example:8443",
		" https://a.example ":            "https://a.example",
		"http://[::1]:8080/x":            "http://[::1]:8080",
	}
	for in, want := range cases {
		if got, ok := Origin(in); !ok || got != want {
			t.Errorf("Origin(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "app.example", "ftp://a.example", "https://u:p@a.example", "https://"} {
		if got, ok := Origin(bad); ok {
			t.Errorf("Origin(%q) = %q, want refused", bad, got)
		}
	}
}

func TestResource(t *testing.T) {
	if got, ok := Resource("https://App.Example:443/mcp/v1/"); !ok || got != "https://app.example/mcp/v1" {
		t.Fatalf("got %q %v", got, ok)
	}
	if _, ok := Resource("https://a.example/mcp/v1?x=1"); ok {
		t.Fatal("a query must be refused")
	}
}

func TestSetAndHas(t *testing.T) {
	s := Set([]string{"https://a.example/mcp", "junk"}, "https://B.example:443")
	if !Has(s, "https://A.EXAMPLE:443/mcp/v1") || !Has(s, "https://b.example") || Has(s, "https://evil.example") {
		t.Fatal("membership is wrong")
	}
}

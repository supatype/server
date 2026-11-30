package origins

import "testing"

func TestOriginRefusesEmptyHostname(t *testing.T) {
	if got, ok := Origin("https://:8443"); ok {
		t.Fatalf("a URL with a port but no host named %q", got)
	}
}

func TestResourceRefusesNonOriginsAndFragments(t *testing.T) {
	for _, bad := range []string{"not a url", "ftp://a.example/x", "https://a.example/x#frag"} {
		if got, ok := Resource(bad); ok {
			t.Errorf("Resource(%q) = %q, want refused", bad, got)
		}
	}
}

func TestHasRefusesAnythingWithoutAnOrigin(t *testing.T) {
	set := Set([]string{"https://a.example"})
	if Has(set, "a.example") {
		t.Fatal("a bare host has no origin and must not match")
	}
}

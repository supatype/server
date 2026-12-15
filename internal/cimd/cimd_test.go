package cimd

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

func TestIsClientIDURL(t *testing.T) {
	for in, want := range map[string]bool{
		"https://app.example.com/client.json":  true,
		"http://app.example.com/client.json":   true,
		"7c1b9f0e-6a58-4d1e-8f5b-0a1f6f0c2b11": false,
		"":                                     false,
	} {
		if got := IsClientIDURL(in); got != want {
			t.Errorf("IsClientIDURL(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestValidateURL(t *testing.T) {
	good := []string{
		"https://app.example.com/client.json",
		"https://app.example.com:443/oauth/client",
		"https://xn--80ak6aa92e.example/client.json",
		"https://app.example.com/a/b/c.json",
	}
	for _, in := range good {
		if _, err := ValidateURL(in); err != nil {
			t.Errorf("ValidateURL(%q) rejected: %v", in, err)
		}
	}
	bad := map[string]string{
		"http://app.example.com/c.json":                        "scheme",
		"HTTPS://app.example.com/c.json":                       "scheme",
		"https://user@app.example.com/c.json":                  "userinfo",
		"https://user:pw@app.example.com/c.json":               "userinfo",
		"https://app.example.com":                              "path",
		"https://app.example.com/":                             "path",
		"https://app.example.com/c.json#frag":                  "fragment",
		"https://app.example.com/c.json#":                      "fragment",
		"https://app.example.com/a/./c.json":                   "dot",
		"https://app.example.com/a/../c.json":                  "dot",
		"https://app.example.com/a/%2e%2e/c":                   "dot",
		"https:///c.json":                                      "host",
		"https://app.example.com/a\\b":                         "backslash",
		"https://app.example.com:8443/c.json":                  "port",
		"https://app.example.com:80/c.json":                    "port",
		"https://app.example.com:0443/c.json":                  "port",
		"https://сlaude.ai/c.json":                             "homograph: Cyrillic es",
		"https://app.éxample.com/c.json":                       "unicode host",
		"https://app.example.com/" + strings.Repeat("a", 2100): "long",
	}
	for in, why := range bad {
		if _, err := ValidateURL(in); err == nil {
			t.Errorf("ValidateURL(%q) accepted, want rejection (%s)", in, why)
		}
	}
}

func TestPublicIP(t *testing.T) {
	public := []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700:4700::1111", "::ffff:8.8.8.8"}
	for _, s := range public {
		if !PublicIP(netip.MustParseAddr(s)) {
			t.Errorf("PublicIP(%s) = false, want true", s)
		}
	}
	private := []string{
		"127.0.0.1", "127.1.2.3", "10.0.0.1", "172.16.0.1", "172.31.255.255", "192.168.1.1",
		"169.254.169.254", "0.0.0.0", "100.64.0.1", "192.0.0.1", "198.18.0.1", "224.0.0.1",
		"255.255.255.255", "240.0.0.1", "::1", "::", "fe80::1", "fc00::1", "fd12:3456::1",
		"ff02::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:169.254.169.254",
		"64:ff9b::7f00:1", "2002:7f00:1::1", "2001:db8::1", "fec0::1",
		"::8.8.8.8", "::127.0.0.1", "::808:808", "::ffff:0:8.8.8.8", "::ffff:0:0:0",
	}
	for _, s := range private {
		if PublicIP(netip.MustParseAddr(s)) {
			t.Errorf("PublicIP(%s) = true, want false", s)
		}
	}
}

func TestCacheLifetime(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	h := func(kv ...string) http.Header {
		out := http.Header{}
		for i := 0; i+1 < len(kv); i += 2 {
			out.Set(kv[i], kv[i+1])
		}
		return out
	}
	cases := []struct {
		name string
		hdr  http.Header
		want time.Duration
	}{
		{"none", h(), MinCacheTTL},
		{"max-age in range", h("Cache-Control", "public, max-age=3600"), time.Hour},
		{"max-age below floor", h("Cache-Control", "max-age=10"), MinCacheTTL},
		{"max-age zero", h("Cache-Control", "max-age=0"), MinCacheTTL},
		{"no-store", h("Cache-Control", "no-store"), MinCacheTTL},
		{"no-cache", h("Cache-Control", "no-cache"), MinCacheTTL},
		{"max-age above ceiling", h("Cache-Control", "max-age=999999999"), MaxCacheTTL},
		{"age is subtracted", h("Cache-Control", "max-age=3600", "Age", "1800"), 30 * time.Minute},
		{"expires", h("Expires", now.Add(2*time.Hour).Format(http.TimeFormat)), 2 * time.Hour},
		{"expires in the past", h("Expires", now.Add(-time.Hour).Format(http.TimeFormat)), MinCacheTTL},
		{"max-age beats expires", h("Cache-Control", "max-age=600", "Expires", now.Add(2*time.Hour).Format(http.TimeFormat)), 10 * time.Minute},
		{"junk max-age", h("Cache-Control", "max-age=abc"), MinCacheTTL},
		{"negative max-age", h("Cache-Control", "max-age=-5"), MinCacheTTL},
		{"quoted max-age", h("Cache-Control", `max-age="900"`), 15 * time.Minute},
	}
	for _, c := range cases {
		if got := CacheLifetime(c.hdr, now); got != c.want {
			t.Errorf("%s: CacheLifetime = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRowIsFor(t *testing.T) {
	url, other := "https://c.example/a.json", "https://c.example/b.json"
	for name, tc := range map[string]struct {
		regType string
		got     *string
		want    bool
	}{
		"the document's row":     {"metadata_document", &url, true},
		"another url":            {"metadata_document", &other, false},
		"no url":                 {"metadata_document", nil, false},
		"a registered client":    {"dynamic", &url, false},
		"an administrator's row": {"manual", nil, false},
	} {
		if got := RowIsFor(tc.regType, "metadata_document", tc.got, url); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

func TestValidateURLRefusesAnUnparseableURL(t *testing.T) {
	if _, err := ValidateURL("https://app.example.com/%zz"); err == nil {
		t.Error("a URL with a bad percent escape was accepted")
	}
}

func TestPublicIPRefusesTheZeroAddress(t *testing.T) {
	if PublicIP(netip.Addr{}) {
		t.Error("PublicIP(invalid) = true, want false")
	}
}

func TestCacheLifetimeCapsAnExpiresFarInTheFuture(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	h := http.Header{}
	h.Set("Expires", now.Add(30*24*time.Hour).Format(http.TimeFormat))
	if got := CacheLifetime(h, now); got != MaxCacheTTL {
		t.Errorf("CacheLifetime = %v, want %v", got, MaxCacheTTL)
	}
}

// The shared address fixture (also read by the outbound sender and copied into Cloud) has a denied
// sample for every denied prefix, each inside its prefix and refused, and nothing else is refused.
func TestSharedAddressFixtureCoversEveryDeniedPrefix(t *testing.T) {
	raw, err := os.ReadFile("../outbound/testdata/denied_addresses.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Denied []struct{ Prefix, Address string }
		Public []string
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	covered := map[netip.Prefix]bool{}
	for _, row := range f.Denied {
		p, addr := netip.MustParsePrefix(row.Prefix), netip.MustParseAddr(row.Address)
		covered[p] = true
		if !p.Contains(addr) || PublicIP(addr) {
			t.Errorf("%s: want a denied address inside %s", row.Address, row.Prefix)
		}
	}
	for _, p := range deniedPrefixes {
		if !covered[p] {
			t.Errorf("the fixture has no sample for %s", p)
		}
	}
	for _, addr := range f.Public {
		if !PublicIP(netip.MustParseAddr(addr)) {
			t.Errorf("%s is public and was refused", addr)
		}
	}
}

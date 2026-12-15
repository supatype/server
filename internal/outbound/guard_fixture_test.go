package outbound

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/supatype/server/internal/cimd"
	"github.com/supatype/server/internal/proxy"
)

type addressFixture struct {
	Denied []struct {
		Prefix  string `json:"prefix"`
		Address string `json:"address"`
	} `json:"denied"`
	Public []string `json:"public"`
}

func loadAddressFixture(t *testing.T) addressFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/denied_addresses.json")
	if err != nil {
		t.Fatal(err)
	}
	var f addressFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// The Direct sender's guard refuses every address the shared fixture denies, without connecting, and
// the fixture's public addresses are ones the guard's policy lets through.
func TestDirectGuardAgreesWithTheSharedAddressFixture(t *testing.T) {
	f := loadAddressFixture(t)
	for _, row := range f.Denied {
		host := row.Address
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		d := &Direct{
			Target: func() *proxy.SiteRebuildTarget {
				return &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildWebhook, URL: "https://" + host + "/hook", Secret: &proxy.EnvRef{Env: "HOOK"}}
			},
			Secret: func(string) (string, bool) { return "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", true },
		}
		got := d.Send(context.Background(), Delivery{ID: "i", Body: []byte(`{}`)})
		if got.Outcome != Final || got.Reason != "the target's address is not a public one" {
			t.Errorf("%s (%s): result = %+v, want the guard's final refusal", row.Address, row.Prefix, got)
		}
	}
	for _, addr := range f.Public {
		if !cimd.PublicIP(netip.MustParseAddr(addr)) {
			t.Errorf("%s: the guard's policy refuses a public address", addr)
		}
	}
}

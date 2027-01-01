package connections

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

func (f *fakeStore) SetSiteAddress(_ context.Context, integration, tenant, address string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row := f.rows[integration+"|"+tenant]
	if row == nil || row.State != store.ConnectionActive || row.KeySealed == nil {
		return false, nil
	}
	row.SiteAddress = &address
	return true, nil
}

func TestASiteAddressIsReadAsAPersonTypesIt(t *testing.T) {
	for typed, want := range map[string]string{
		" https://shop.example.com/ ":  "https://shop.example.com",
		"shop.example.com":             "https://shop.example.com",
		"https://example.com/shop/":    "https://example.com/shop",
		"https://Shop.Example.com:443": "https://shop.example.com",
		"http://localhost:3000":        "http://localhost:3000",
		"localhost:3000":               "https://localhost:3000",
		"http://127.0.0.1:8080":        "http://127.0.0.1:8080",
	} {
		if got, err := siteAddress(typed); err != nil || got != want {
			t.Errorf("%q = %q, %v", typed, got, err)
		}
	}
	for _, typed := range []string{
		"", "   ", "shop", "javascript:alert(1)", "javascript://shop.example.com/%0aalert(1)", "ftp://shop.example.com",
		"https://", "https://a b.com", "https://me:pw@shop.example.com", "https://shop.example.com?next=x",
		"https://shop.example.com/#top", "//evil.example.com", "https://.", strings.Repeat("a", maxSiteAddress) + ".com",
	} {
		if got, err := siteAddress(typed); err == nil {
			t.Errorf("%q was taken as %q", typed, got)
		}
	}
}

// askingRig is a rig whose integration asks for the address of the project's site.
func askingRig(t *testing.T) *pastedRig {
	g := newPastedRig(t, onCipher(t), nil)
	g.m.set = func() *spec.Set {
		set := pastedSet()
		set.Integrations["acme"].Connection.SiteAddress = true
		return set
	}
	return g
}

func putBody(key, site string) string { return `{"key":"` + key + `","siteAddress":"` + site + `"}` }

func TestAnAskedForSiteAddressIsNeededWithTheFirstKeyAndKeptByTheNext(t *testing.T) {
	g := askingRig(t)
	if _, status, _ := g.call(http.MethodGet, "acme", ""); status["asksSiteAddress"] != true || status["siteAddress"] != nil {
		t.Errorf("before connecting = %v", status)
	}
	for body, want := range map[string]string{
		putBody(pastedKeyText, ""):     "site_address_needed",
		putBody(pastedKeyText, "shop"): "bad_site_address",
	} {
		if code, answer, _ := g.call(http.MethodPut, "acme", body); code != http.StatusBadRequest || answer["code"] != want {
			t.Errorf("%s = %d %v", body, code, answer)
		}
	}
	if len(g.sent) != 0 {
		t.Fatalf("the key went out before the address was good: %+v", g.sent)
	}
	if code, answer, raw := g.call(http.MethodPut, "acme", putBody(pastedKeyText, "shop.example.com")); code != http.StatusOK || answer["siteAddress"] != "https://shop.example.com" {
		t.Fatalf("connect = %d %s", code, raw)
	}
	if code, answer, raw := g.connect(pastedKeyTwo); code != http.StatusOK || answer["siteAddress"] != "https://shop.example.com" {
		t.Errorf("replace = %d %s", code, raw)
	}
}

func TestTheSiteAddressChangesOnItsOwnAndGoesOutWithTheKey(t *testing.T) {
	g := askingRig(t)
	const path, body = "acme/site-address", `{"siteAddress":"https://new.example.com/"}`
	if code, answer, _ := g.call(http.MethodPut, path, body); code != http.StatusConflict || answer["code"] != "no_connection" {
		t.Errorf("with nothing connected = %d %v", code, answer)
	}
	g.call(http.MethodPut, "acme", putBody(pastedKeyText, "https://old.example.com"))
	calls := len(g.sent)
	if code, answer, raw := g.call(http.MethodPut, path, body); code != http.StatusOK || answer["siteAddress"] != "https://new.example.com" {
		t.Fatalf("change = %d %s", code, raw)
	}
	if code, answer, _ := g.call(http.MethodPut, path, `{"siteAddress":"nope"}`); code != http.StatusBadRequest || answer["code"] != "bad_site_address" {
		t.Errorf("a bad address = %d %v", code, answer)
	}
	if len(g.sent) != calls {
		t.Error("changing the address called the setup hook")
	}
	rec := (&handoutRig{t: t, handler: HandoutHandler(g.m, func() string { return serviceKey })}).ok("acme", "{}")
	if !strings.Contains(rec.Body.String(), `"key":"`+pastedKeyText+`"`) || !strings.Contains(rec.Body.String(), `"siteAddress":"https://new.example.com"`) {
		t.Errorf("hand-out = %d %s", rec.Code, rec.Body)
	}
}

func TestAnIntegrationThatDoesNotAskTakesNoSiteAddress(t *testing.T) {
	g := newPastedRig(t, onCipher(t), nil)
	if code, answer, raw := g.call(http.MethodPut, "acme", putBody(pastedKeyText, "https://shop.example.com")); code != http.StatusOK || answer["siteAddress"] != nil {
		t.Errorf("connect = %d %s", code, raw)
	}
	if code, _, _ := g.call(http.MethodPut, "acme/site-address", `{"siteAddress":"https://shop.example.com"}`); code != http.StatusNotFound {
		t.Errorf("change = %d", code)
	}
}

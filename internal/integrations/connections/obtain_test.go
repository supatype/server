package connections

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
)

func TestObtainStoresTheKeySealed(t *testing.T) {
	h := newHarness(t, nil)
	if err := h.m.ObtainOnSignIn(context.Background(), "stored", "account1", exchangeIn); err != nil {
		t.Fatal(err)
	}
	form := h.lastForm()
	if form.Get("grant_type") != "exchange" || form.Get("subject_token") != exchangeIn ||
		form.Get("account") != "account1" || form.Get("client_secret") != clientVal {
		t.Fatalf("the exchange form was not filled from the sign-in: %v", form)
	}
	row := h.st.rows["stored|account1"]
	if row == nil || row.KeySealed == nil || row.RenewalSealed == nil {
		t.Fatalf("nothing was stored: %+v", row)
	}
	for _, sealed := range []string{*row.KeySealed, *row.RenewalSealed} {
		if strings.Contains(sealed, newKey) || strings.Contains(sealed, newRenewal) {
			t.Fatalf("a stored value is not sealed: %q", sealed)
		}
	}
	if row.KeyID == nil || *row.KeyID != "k1" {
		t.Errorf("key id = %v", row.KeyID)
	}
	want := h.clock.Add(time.Hour)
	if row.KeyExpiresAt == nil || !row.KeyExpiresAt.Equal(want) {
		t.Errorf("key expiry = %v, want %v", row.KeyExpiresAt, want)
	}
	if row.RenewalExpiresAt == nil || !row.RenewalExpiresAt.Equal(h.clock.Add(90*24*time.Hour)) {
		t.Errorf("renewal expiry = %v", row.RenewalExpiresAt)
	}
	got, err := h.m.Current(context.Background(), "stored", "account1")
	if err != nil || got.Value != newKey || len(got.Scopes) != 2 || got.Kind != "token-exchange" {
		t.Fatalf("current = %+v, %v", got, err)
	}
	h.assertQuiet()
}

func TestObtainReadsTheFieldNamesTheDefinitionGives(t *testing.T) {
	h := newHarness(t, func(it *spec.Integration) {
		it.Connection.Response = spec.ResponsePaths{
			Key: "data.key", ExpiresIn: "data.ttl", Renewal: "data.again", RenewalExpiresIn: "data.again_ttl", Scopes: "data.can",
		}
	})
	h.answer(200, `{"data":{"key":"`+newKey+`","ttl":"60","again":"`+newRenewal+`","again_ttl":120,"can":["a","b",7,""]}}`)
	if err := h.m.ObtainOnSignIn(context.Background(), "stored", "account1", exchangeIn); err != nil {
		t.Fatal(err)
	}
	row := h.st.rows["stored|account1"]
	if !row.KeyExpiresAt.Equal(h.clock.Add(time.Minute)) || !row.RenewalExpiresAt.Equal(h.clock.Add(2*time.Minute)) {
		t.Errorf("expiries = %v, %v", row.KeyExpiresAt, row.RenewalExpiresAt)
	}
	if len(row.Scopes) != 2 || row.Scopes[0] != "a" || row.Scopes[1] != "b" {
		t.Errorf("scopes = %v", row.Scopes)
	}
}

func TestObtainWithOnlyAKeyStoresNoRenewalAndNoExpiry(t *testing.T) {
	h := newHarness(t, nil)
	h.answer(200, `{"access_token":"`+newKey+`","expires_in":"soon"}`)
	if err := h.m.ObtainOnSignIn(context.Background(), "stored", "account1", exchangeIn); err != nil {
		t.Fatal(err)
	}
	row := h.st.rows["stored|account1"]
	if row.RenewalSealed != nil || row.KeyExpiresAt != nil || row.RenewalExpiresAt != nil {
		t.Errorf("unexpected renewal or expiry: %+v", row)
	}
}

func TestObtainRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("a refusal by the outside service stores nothing", func(t *testing.T) {
		h := newHarness(t, nil)
		h.answer(403, `{"error":"`+newKey+`"}`)
		err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn)
		var se *StatusError
		if !errors.As(err, &se) || se.Status != 403 || len(h.st.rows) != 0 {
			t.Fatalf("err = %v rows = %v", err, h.st.rows)
		}
		if strings.Contains(err.Error(), newKey) {
			t.Error("the error carries the body")
		}
		h.assertQuiet()
	})
	t.Run("a redirect is not followed", func(t *testing.T) {
		h := newHarness(t, nil)
		other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the redirect was followed") }))
		defer other.Close()
		h.handle = func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		}
		err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn)
		var se *StatusError
		if !errors.As(err, &se) || se.Status != http.StatusTemporaryRedirect {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("an unreachable service", func(t *testing.T) {
		h := newHarness(t, nil)
		h.srv.Close()
		if err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn); !errors.Is(err, ErrUnreachable) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a body that is not JSON, or has no key", func(t *testing.T) {
		for _, body := range []string{"nope", `{}`, `{"access_token":5}`, `{"access_token":""}`} {
			h := newHarness(t, nil)
			h.answer(200, body)
			if err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn); !errors.Is(err, ErrBadKeyResponse) {
				t.Errorf("body %q: err = %v", body, err)
			}
		}
	})
	t.Run("encryption off refuses to store", func(t *testing.T) {
		h := newHarness(t, nil)
		h.m.cipher = mustCipher(t, "", "", nil)
		err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn)
		if !errors.Is(err, ErrEncryptionKeyMissing) || len(h.st.rows) != 0 {
			t.Fatalf("err = %v rows = %v", err, h.st.rows)
		}
		h.assertQuiet()
	})
	t.Run("a tenant outside the pattern never reaches a URL", func(t *testing.T) {
		h := newHarness(t, nil)
		for _, tenant := range []string{"Account.example.com/x", "", "a b", "account1/../x"} {
			if err := h.m.ObtainOnSignIn(ctx, "stored", tenant, exchangeIn); !errors.Is(err, ErrBadTenant) {
				t.Errorf("tenant %q: err = %v", tenant, err)
			}
		}
		if h.calls.Load() != 0 {
			t.Error("the outside service was called")
		}
	})
}

func TestObtainNeedsAnExchangeDefinition(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(*spec.Integration){
		"not token-exchange": func(it *spec.Integration) { it.Connection.Obtain = "oauth-code" },
		"no exchange form":   func(it *spec.Integration) { it.Connection.Exchange = nil },
		"no keyUrl":          func(it *spec.Integration) { it.Connection.KeyURL = "" },
		"no connection":      func(it *spec.Integration) { it.Connection = nil },
	}
	for name, tweak := range cases {
		h := newHarness(t, tweak)
		if err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	h := newHarness(t, nil)
	if err := h.m.ObtainOnSignIn(ctx, "ghost", "account1", exchangeIn); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("unknown integration: err = %v", err)
	}
	h.m.set = func() *spec.Set { return nil }
	if err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("no manifest: err = %v", err)
	}
}

func TestObtainFailsClearlyOnABadDefinition(t *testing.T) {
	ctx := context.Background()
	t.Run("an unknown placeholder in keyUrl", func(t *testing.T) {
		h := newHarness(t, func(it *spec.Integration) { it.Connection.KeyURL = "http://x/{nope}" })
		if err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn); err == nil || !strings.Contains(err.Error(), "keyUrl") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("an unknown placeholder in the form", func(t *testing.T) {
		h := newHarness(t, func(it *spec.Integration) {
			it.Connection.Exchange.Form["x"] = spec.Value{Literal: "{nope}"}
		})
		if err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn); err == nil || !strings.Contains(err.Error(), "exchange form") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a secret that is not set", func(t *testing.T) {
		h := newHarness(t, nil)
		h.m.secrets = mapSecrets{}
		if err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn); !errors.Is(err, spec.ErrSecretMissing) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a tenantPattern that does not compile", func(t *testing.T) {
		h := newHarness(t, func(it *spec.Integration) { it.TenantPattern = "(" })
		if err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn); err == nil || !strings.Contains(err.Error(), "tenantPattern") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("an address that is not a URL", func(t *testing.T) {
		h := newHarness(t, func(it *spec.Integration) { it.Connection.KeyURL = "http://bad host/" })
		if err := h.m.ObtainOnSignIn(ctx, "stored", "account1", exchangeIn); !errors.Is(err, ErrUnreachable) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestParseHelpers(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	doc := map[string]any{
		"n": float64(30), "s": " 45 ", "neg": float64(-1), "zero": float64(0), "huge": float64(1e12),
		"text": "abc", "flag": true, "csv": "a, b c", "list": []any{"x"}, "num": float64(1),
	}
	cases := map[string]*time.Time{
		"n": ptr(now.Add(30 * time.Second)), "s": ptr(now.Add(45 * time.Second)),
		"neg": nil, "zero": nil, "huge": nil, "text": nil, "flag": nil, "missing": nil,
	}
	for path, want := range cases {
		got := lifetimeAt(doc, path, now)
		if (got == nil) != (want == nil) || (got != nil && !got.Equal(*want)) {
			t.Errorf("lifetimeAt(%q) = %v, want %v", path, got, want)
		}
	}
	if got := scopesAt(doc, "csv"); len(got) != 3 {
		t.Errorf("csv scopes = %v", got)
	}
	if got := scopesAt(doc, "num"); got != nil {
		t.Errorf("number scopes = %v", got)
	}
	if got := scopesAt(doc, "missing"); got != nil {
		t.Errorf("missing scopes = %v", got)
	}
	if s, ok := stringAt(doc, "num"); ok || s != "" {
		t.Errorf("stringAt(number) = %q, %v", s, ok)
	}
}

func ptr[T any](v T) *T { return &v }

func TestTheNetworkErrorOfASlowServerIsUnreachable(t *testing.T) {
	h := newHarness(t, nil)
	h.m.WithHTTPClient(&http.Client{Timeout: 20 * time.Millisecond})
	h.handle = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	if err := h.m.ObtainOnSignIn(context.Background(), "stored", "account1", exchangeIn); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("err = %v", err)
	}
}

func TestABodyCutShortIsUnreachableNotAHalfKey(t *testing.T) {
	h := newHarness(t, nil)
	h.handle = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "500")
		_, _ = w.Write([]byte(`{"access_token":"` + newKey))
	}
	if err := h.m.ObtainOnSignIn(context.Background(), "stored", "account1", exchangeIn); !errors.Is(err, ErrUnreachable) || len(h.st.rows) != 0 {
		t.Fatalf("err = %v rows = %v", err, h.st.rows)
	}
}

func TestStatusErrorSaysWhoAndWhatAndNothingElse(t *testing.T) {
	msg := (&StatusError{Integration: "acme", Status: 429}).Error()
	if msg != "connections: integration acme: the outside service answered 429" {
		t.Errorf("message = %q", msg)
	}
}

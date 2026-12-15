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
	"github.com/supatype/server/internal/integrations/store"
)

func TestRenewTenantRenewsAKeyWithinItsMargin(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	if err := h.m.RenewTenant(context.Background(), "stored", "t1"); err != nil {
		t.Fatalf("RenewTenant: %v", err)
	}
	if h.calls.Load() != 1 || h.current() != newKey {
		t.Fatalf("calls = %d, current = %q", h.calls.Load(), h.current())
	}
	h.assertQuiet()
}

func TestRenewTenantLeavesAKeyOutsideItsMarginAlone(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(2 * time.Hour)
	if err := h.m.RenewTenant(context.Background(), "stored", "t1"); err != nil {
		t.Fatalf("RenewTenant: %v", err)
	}
	if h.calls.Load() != 0 || h.current() != oldKey {
		t.Fatalf("calls = %d, current = %q", h.calls.Load(), h.current())
	}
}

func TestRenewTenantHasNothingToDoForAnIntegrationThatCannotRenew(t *testing.T) {
	noBlock := newHarness(t, func(it *spec.Integration) { it.Connection.Renew = nil })
	noBlock.seed(time.Minute)
	static := newHarness(t, func(it *spec.Integration) { it.Connection.Obtain = "static" })
	static.seed(time.Minute)
	noManifest := newHarness(t, nil)
	noManifest.seed(time.Minute)
	noManifest.m.set = func() *spec.Set { return nil }
	for name, h := range map[string]*harness{"no renew block": noBlock, "static": static, "no manifest": noManifest} {
		if err := h.m.RenewTenant(context.Background(), "stored", "t1"); err != nil || h.calls.Load() != 0 {
			t.Errorf("%s: err = %v, calls = %d", name, err, h.calls.Load())
		}
	}
	h := newHarness(t, nil)
	if err := h.m.RenewTenant(context.Background(), "ghost", "t1"); err != nil || h.calls.Load() != 0 {
		t.Errorf("unknown integration: err = %v, calls = %d", err, h.calls.Load())
	}
}

func TestRenewTenantReportsAFinalRefusalAsNeedsReauth(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	h.answer(401, `{"error":"`+oldRenewal+`"}`)
	err := h.m.RenewTenant(context.Background(), "stored", "t1")
	if !errors.Is(err, ErrNeedsReauth) || h.row().State != store.ConnectionNeedsReauth {
		t.Fatalf("err = %v, state = %s", err, h.row().State)
	}
	h.assertQuiet()
}

func TestRenewTenantReportsATransientFailureAndKeepsTheOldKey(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	h.answer(503, `down`)
	err := h.m.RenewTenant(context.Background(), "stored", "t1")
	if !errors.Is(err, ErrRenewalFailed) || h.current() != oldKey {
		t.Fatalf("err = %v, current = %q", err, h.current())
	}
	// Inside the backoff the same row lock rules apply: nothing more is sent, the stored key stands.
	if err := h.m.RenewTenant(context.Background(), "stored", "t1"); err != nil || h.calls.Load() != 1 {
		t.Fatalf("inside the backoff: err = %v, calls = %d", err, h.calls.Load())
	}
	h.assertQuiet()
}

// handoutOf serves the hand-out over the harness's manager, renewing through RenewTenant. The
// harness clock is moved to the real time because the hand-out reads the key's expiry against it.
func handoutOf(t *testing.T, h *harness) http.Handler {
	t.Helper()
	return HandoutHandler(h.m, func() string { return serviceKey }, WithRenewer(h.m.RenewTenant))
}

func askForKey(h http.Handler) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/integrations/v1/connections/stored/key", strings.NewReader(`{"tenant":"t1"}`))
	req.SetPathValue("integration", "stored")
	req.Header.Set("Authorization", "Bearer "+serviceKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func realClockHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, func(it *spec.Integration) { it.Connection.BaseURL = "https://api.example.test" })
	h.clock = time.Now()
	return h
}

func TestHandoutRenewsAKeyAboutToExpireThroughTheManager(t *testing.T) {
	h := realClockHarness(t)
	h.seed(20 * time.Second)
	rec := askForKey(handoutOf(t, h))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), newKey) || strings.Contains(rec.Body.String(), oldKey) {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
	}
	if h.calls.Load() != 1 {
		t.Errorf("renewal calls = %d, want 1", h.calls.Load())
	}
}

func TestHandoutDoesNotRenewAKeyThatStillHasTimeThroughTheManager(t *testing.T) {
	h := realClockHarness(t)
	h.seed(30 * time.Minute)
	rec := askForKey(handoutOf(t, h))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), oldKey) || h.calls.Load() != 0 {
		t.Fatalf("answer = %d %s, calls = %d", rec.Code, rec.Body.String(), h.calls.Load())
	}
}

func TestHandoutAnswersTheRenewalFailuresOfTheManager(t *testing.T) {
	cases := map[string]struct {
		status int
		want   int
		code   string
	}{
		"final refusal":     {401, http.StatusConflict, "needs_reauth"},
		"outside service":   {503, http.StatusServiceUnavailable, "renewal_failed"},
		"another final one": {400, http.StatusConflict, "needs_reauth"},
	}
	for name, c := range cases {
		h := realClockHarness(t)
		h.seed(20 * time.Second)
		h.answer(c.status, `{"error":"`+oldRenewal+`"}`)
		rec := askForKey(handoutOf(t, h))
		if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.code) {
			t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body.String(), c.want, c.code)
		}
		if strings.Contains(rec.Body.String(), oldRenewal) || strings.Contains(rec.Body.String(), oldKey) {
			t.Errorf("%s: the answer carries a stored value: %s", name, rec.Body.String())
		}
	}
}

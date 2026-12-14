package connections

import (
	"context"
	"testing"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// seedLongLived stores a key with no expiry, as an imported long-lived key looks.
func seedLongLived(h *harness) {
	h.seed(time.Hour)
	h.row().KeyExpiresAt = nil
}

func attempted(at time.Time) *store.KeySwap {
	return &store.KeySwap{State: store.KeySwapAttempted, AttemptedAt: at}
}

func TestSwapDueRule(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	later := now.Add(time.Hour)
	stale := attempted(now.Add(-time.Hour))
	cases := []struct {
		name string
		row  store.Connection
		want bool
	}{
		{"never expires, no swap", store.Connection{State: store.ConnectionActive}, true},
		{"never expires, failed", store.Connection{State: store.ConnectionActive, KeySwap: &store.KeySwap{State: store.KeySwapFailed}}, true},
		{"never expires, done", store.Connection{State: store.ConnectionActive, KeySwap: &store.KeySwap{State: store.KeySwapDone}}, false},
		{"never expires, fresh attempt", store.Connection{State: store.ConnectionActive, KeySwap: attempted(now.Add(-time.Minute))}, false},
		{"never expires, stale attempt", store.Connection{State: store.ConnectionActive, KeySwap: stale}, true},
		{"expires, no swap", store.Connection{State: store.ConnectionActive, KeyExpiresAt: &later}, false},
		{"expires, failed", store.Connection{State: store.ConnectionActive, KeyExpiresAt: &later, KeySwap: &store.KeySwap{State: store.KeySwapFailed}}, false},
		{"expires, stale attempt", store.Connection{State: store.ConnectionActive, KeyExpiresAt: &later, KeySwap: stale}, true},
		{"expires, done", store.Connection{State: store.ConnectionActive, KeyExpiresAt: &later, KeySwap: &store.KeySwap{State: store.KeySwapDone}}, false},
		{"static", store.Connection{State: store.ConnectionActive, KeyKind: "static"}, false},
		{"needs reauth", store.Connection{State: store.ConnectionNeedsReauth}, false},
		{"removed", store.Connection{State: store.ConnectionRemoved}, false},
	}
	for _, tc := range cases {
		if got := swapDue(&tc.row, now); got != tc.want {
			t.Errorf("%s: swapDue = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestThePassSwapsALongLivedKeyOnce(t *testing.T) {
	h := newHarness(t, nil)
	seedLongLived(h)
	rep := renewNow(t, h)
	if rep.Swapped != 1 || rep.SwapInterrupted != 0 || rep.Renewed != 0 || h.calls.Load() != 1 {
		t.Fatalf("report = %+v calls = %d", rep, h.calls.Load())
	}
	if h.current() != newKey || h.row().KeySwap.State != store.KeySwapDone || h.lastForm().Get("grant_type") != "swap" {
		t.Fatalf("row = %+v", h.row())
	}
	if again := renewNow(t, h); again != (RenewReport{}) || h.calls.Load() != 1 {
		t.Fatalf("a second pass = %+v calls = %d", again, h.calls.Load())
	}
	h.assertQuiet()
}

func TestAnIntegrationWithOnlyASwapIsSwapped(t *testing.T) {
	h := newHarness(t, func(it *spec.Integration) { it.Connection.Renew = nil })
	seedLongLived(h)
	if rep := renewNow(t, h); rep != (RenewReport{Swapped: 1}) || h.current() != newKey {
		t.Fatalf("report = %+v", rep)
	}
	if rep := renewNow(t, h); rep != (RenewReport{}) || h.calls.Load() != 1 {
		t.Fatalf("a second pass = %+v", rep)
	}
}

func TestAStaleAttemptedSwapMarksNeedsReauthAndSkipsRenewal(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	h.row().KeySwap = attempted(h.clock.Add(-time.Hour))
	rep := renewNow(t, h)
	if rep != (RenewReport{SwapInterrupted: 1}) || h.calls.Load() != 0 {
		t.Fatalf("report = %+v calls = %d", rep, h.calls.Load())
	}
	if h.row().State != store.ConnectionNeedsReauth {
		t.Fatalf("state = %q", h.row().State)
	}
	if again := renewNow(t, h); again != (RenewReport{}) {
		t.Fatalf("a connection that needs the owner was visited again: %+v", again)
	}
}

func TestAFreshAttemptedSwapIsLeftAlone(t *testing.T) {
	h := newHarness(t, nil)
	seedLongLived(h)
	h.row().KeySwap = attempted(h.clock.Add(-time.Minute))
	if rep := renewNow(t, h); rep != (RenewReport{}) || h.calls.Load() != 0 || h.row().State != store.ConnectionActive {
		t.Fatalf("report = %+v calls = %d state = %q", rep, h.calls.Load(), h.row().State)
	}
}

func TestAnExpiringKeyWithNoSwapRecordIsRenewedNotSwapped(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	rep := renewNow(t, h)
	if rep != (RenewReport{Renewed: 1}) || h.lastForm().Get("grant_type") != "refresh_token" || h.row().KeySwap != nil {
		t.Fatalf("report = %+v swap = %+v", rep, h.row().KeySwap)
	}
}

func TestAFailedSwapOnAnExpiringKeyIsNotRetriedByThePass(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Hour)
	h.row().KeySwap = &store.KeySwap{State: store.KeySwapFailed, AttemptedAt: h.clock.Add(-time.Hour)}
	if rep := renewNow(t, h); rep != (RenewReport{}) || h.calls.Load() != 0 {
		t.Fatalf("report = %+v calls = %d", rep, h.calls.Load())
	}
}

func TestAnIntegrationWithoutASwapIsUntouched(t *testing.T) {
	h := newHarness(t, func(it *spec.Integration) { it.Connection.Swap = nil })
	seedLongLived(h)
	if rep := renewNow(t, h); rep != (RenewReport{}) || h.calls.Load() != 0 || h.row().KeySwap != nil {
		t.Fatalf("report = %+v calls = %d", rep, h.calls.Load())
	}
}

func TestIntegrationsThePassHasNothingToDoFor(t *testing.T) {
	it := spec.Integration{Connection: &spec.Connection{Obtain: "static", KeyURL: "https://x", Swap: &spec.Form{}}}
	if swappable(it) || passable(it) {
		t.Error("a static key is swapped or visited")
	}
	if passable(spec.Integration{}) || passable(spec.Integration{Connection: &spec.Connection{Obtain: "token-exchange"}}) {
		t.Error("an integration with no renew or swap is visited")
	}
	if swappable(spec.Integration{Connection: &spec.Connection{Obtain: "token-exchange", Swap: &spec.Form{}}}) {
		t.Error("a swap with no keyUrl is swappable")
	}
}

func TestARefusedSwapInThePassBacksOff(t *testing.T) {
	h := newHarness(t, nil)
	seedLongLived(h)
	h.answer(422, `no`)
	if rep := renewNow(t, h); rep != (RenewReport{Retrying: 1}) || h.calls.Load() != 1 {
		t.Fatalf("report = %+v calls = %d", rep, h.calls.Load())
	}
	if rep := renewNow(t, h); rep != (RenewReport{Skipped: 1}) || h.calls.Load() != 1 {
		t.Fatalf("inside the backoff: %+v calls = %d", rep, h.calls.Load())
	}
	h.clock = h.clock.Add(time.Hour)
	h.answer(200, goodAnswer)
	if rep := renewNow(t, h); rep.Swapped != 1 || h.current() != newKey {
		t.Fatalf("after the backoff: %+v", rep)
	}
	h.assertQuiet()
}

func TestASwapStepThatCannotReadTheRowBacksOff(t *testing.T) {
	h := newHarness(t, nil)
	seedLongLived(h)
	h.st.failNth("lock", 1)
	if rep := renewNow(t, h); rep != (RenewReport{Retrying: 1}) || h.calls.Load() != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestASwapStepSkipsARowAnotherReplicaHoldsOrThatIsGone(t *testing.T) {
	h := newHarness(t, nil)
	seedLongLived(h)
	it := h.m.set().Integrations["stored"]
	h.st.held["stored|t1"] = true
	if got := h.m.swapStep(context.Background(), it, "t1"); got != swapNone {
		t.Errorf("a held row: %v", got)
	}
	if got := h.m.swapStep(context.Background(), it, "nobody"); got != swapNone {
		t.Errorf("a missing row: %v", got)
	}
}

func TestASwapStepReportsARaceWithAnotherSwapOrReauth(t *testing.T) {
	cases := map[string]struct {
		change func(*store.Connection, time.Time)
		want   swapOutcome
	}{
		"another swap started": {func(r *store.Connection, now time.Time) { r.KeySwap = attempted(now) }, swapContended},
		"owner needed":         {func(r *store.Connection, _ time.Time) { r.State = store.ConnectionNeedsReauth }, swapStopped},
	}
	for name, tc := range cases {
		h := newHarness(t, nil)
		seedLongLived(h)
		h.m.store = &lockHookStore{fakeStore: h.st, nth: 2, hook: func() { tc.change(h.st.rows["stored|t1"], h.clock) }}
		if got := h.m.swapStep(context.Background(), h.m.set().Integrations["stored"], "t1"); got != tc.want || h.calls.Load() != 0 {
			t.Errorf("%s: outcome = %v calls = %d", name, got, h.calls.Load())
		}
	}
}

func TestSignInClearsAnInterruptedSwapSoThePassLeavesTheNewKeyAlone(t *testing.T) {
	h := newHarness(t, nil)
	seedLongLived(h)
	h.row().KeySwap = attempted(h.clock.Add(-time.Hour))
	h.row().State = store.ConnectionNeedsReauth
	if err := h.m.ObtainOnSignIn(context.Background(), "stored", "t1", exchangeIn); err != nil {
		t.Fatal(err)
	}
	if row := h.row(); row.KeySwap != nil || row.State != store.ConnectionActive {
		t.Fatalf("sign-in left swap = %+v state = %q", row.KeySwap, row.State)
	}
	h.clock = h.clock.Add(2 * swapStaleAfter)
	h.row().KeyExpiresAt = ptr(h.clock.Add(time.Hour))
	if rep := renewNow(t, h); rep != (RenewReport{}) || h.row().State != store.ConnectionActive {
		t.Fatalf("report = %+v state = %q", rep, h.row().State)
	}
}

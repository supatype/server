package connections

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

func TestSwapKeyStoresTheNewKeyOnceAndOnlyOnce(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Hour)
	var stateAtSend string
	h.handle = func(w http.ResponseWriter, _ *http.Request) {
		// The attempt must be on record before the request is sent.
		h.st.mu.Lock()
		if sw := h.st.rows["stored|t1"].KeySwap; sw != nil {
			stateAtSend = sw.State
		}
		h.st.mu.Unlock()
		_, _ = w.Write([]byte(goodAnswer))
	}
	if err := h.m.SwapKey(context.Background(), "stored", "t1"); err != nil {
		t.Fatal(err)
	}
	if stateAtSend != store.KeySwapAttempted {
		t.Errorf("state when the request arrived = %q", stateAtSend)
	}
	if form := h.lastForm(); form.Get("old_key") != oldKey || form.Get("grant_type") != "swap" {
		t.Errorf("swap form = %v", form)
	}
	if h.current() != newKey || h.row().KeySwap.State != store.KeySwapDone {
		t.Fatalf("row = %+v", h.row())
	}
	if err := h.m.SwapKey(context.Background(), "stored", "t1"); err != nil || h.calls.Load() != 1 {
		t.Fatalf("a second swap = %v, calls = %d", err, h.calls.Load())
	}
	h.assertQuiet()
}

func TestARefusedSwapIsRecordedAndMayBeTriedAgain(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Hour)
	h.answer(422, `no`)
	err := h.m.SwapKey(context.Background(), "stored", "t1")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 422 {
		t.Fatalf("err = %v", err)
	}
	if h.row().KeySwap.State != store.KeySwapFailed || h.current() != oldKey {
		t.Fatalf("row = %+v", h.row())
	}
	h.answer(200, goodAnswer)
	if err := h.m.SwapKey(context.Background(), "stored", "t1"); err != nil || h.current() != newKey {
		t.Fatalf("retry = %v", err)
	}
}

func TestAnInterruptedSwapIsNotSentAgain(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Hour)
	h.row().KeySwap = &store.KeySwap{State: store.KeySwapAttempted, AttemptedAt: h.clock.Add(-time.Hour)}
	if err := h.m.SwapKey(context.Background(), "stored", "t1"); !errors.Is(err, ErrSwapInterrupted) || h.calls.Load() != 0 {
		t.Fatalf("err = %v calls = %d", err, h.calls.Load())
	}
	if h.row().State != store.ConnectionNeedsReauth {
		t.Fatalf("an interrupted swap left the connection %q", h.row().State)
	}
	h.row().State = store.ConnectionActive
	h.row().KeySwap = &store.KeySwap{State: store.KeySwapAttempted, AttemptedAt: h.clock.Add(-time.Minute)}
	if err := h.m.SwapKey(context.Background(), "stored", "t1"); !errors.Is(err, ErrSwapInProgress) || h.calls.Load() != 0 {
		t.Fatalf("err = %v calls = %d", err, h.calls.Load())
	}
	if h.row().State != store.ConnectionActive {
		t.Fatalf("a swap still in progress marked the connection %q", h.row().State)
	}
}

func TestAnInterruptedSwapThenStaysRefusedAsNeedsReauth(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Hour)
	h.row().KeySwap = &store.KeySwap{State: store.KeySwapAttempted, AttemptedAt: h.clock.Add(-time.Hour)}
	_ = h.m.SwapKey(context.Background(), "stored", "t1")
	if err := h.m.SwapKey(context.Background(), "stored", "t1"); !errors.Is(err, ErrNeedsReauth) || h.calls.Load() != 0 {
		t.Fatalf("err = %v calls = %d", err, h.calls.Load())
	}
}

func TestAnInterruptedSwapThatCannotBeMarkedSaysSoAndSendsNothing(t *testing.T) {
	for _, op := range []string{"state", "commit"} {
		h := newHarness(t, nil)
		h.seed(time.Hour)
		h.row().KeySwap = &store.KeySwap{State: store.KeySwapAttempted, AttemptedAt: h.clock.Add(-time.Hour)}
		h.st.failNth(op, 1)
		err := h.m.SwapKey(context.Background(), "stored", "t1")
		if !errors.Is(err, ErrSwapInterrupted) || !errors.Is(err, errInjected) || h.calls.Load() != 0 {
			t.Errorf("%s: err = %v calls = %d", op, err, h.calls.Load())
		}
		if h.row().State != store.ConnectionActive {
			t.Errorf("%s: the connection changed to %q", op, h.row().State)
		}
	}
}

func TestASwapWhileTheRowIsLockedIsInProgress(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Hour)
	h.st.held["stored|t1"] = true
	if err := h.m.SwapKey(context.Background(), "stored", "t1"); !errors.Is(err, ErrSwapInProgress) {
		t.Fatalf("err = %v", err)
	}
}

func TestSwapKeyRefusesWhatCannotBeSwapped(t *testing.T) {
	ctx := context.Background()
	t.Run("no connection row", func(t *testing.T) {
		h := newHarness(t, nil)
		if err := h.m.SwapKey(ctx, "stored", "t1"); !errors.Is(err, ErrNoConnection) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("needs reauth and removed", func(t *testing.T) {
		for state, want := range map[string]error{store.ConnectionNeedsReauth: ErrNeedsReauth, store.ConnectionRemoved: ErrRemoved} {
			h := newHarness(t, nil)
			h.seed(time.Hour)
			h.row().State = state
			if err := h.m.SwapKey(ctx, "stored", "t1"); !errors.Is(err, want) {
				t.Errorf("%s: err = %v", state, err)
			}
		}
	})
	t.Run("no stored key", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seed(time.Hour)
		h.row().KeySealed = nil
		if err := h.m.SwapKey(ctx, "stored", "t1"); !errors.Is(err, ErrNoConnection) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a key that cannot be opened", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seed(time.Hour)
		other := testKey(9)
		h.m.cipher = mustCipher(t, "k9", other, map[string]string{"k9": other})
		if err := h.m.SwapKey(ctx, "stored", "t1"); !errors.Is(err, ErrEncryptionKeyMissing) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no swap request", func(t *testing.T) {
		h := newHarness(t, func(it *spec.Integration) { it.Connection.Swap = nil })
		h.seed(time.Hour)
		if err := h.m.SwapKey(ctx, "stored", "t1"); !errors.Is(err, ErrSwapNotConfigured) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("unknown integration", func(t *testing.T) {
		h := newHarness(t, nil)
		if err := h.m.SwapKey(ctx, "ghost", "t1"); !errors.Is(err, ErrNotConfigured) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("tenant outside the pattern", func(t *testing.T) {
		h := newHarness(t, nil)
		if err := h.m.SwapKey(ctx, "stored", "Bad Tenant"); !errors.Is(err, ErrBadTenant) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a bad keyUrl", func(t *testing.T) {
		h := newHarness(t, func(it *spec.Integration) { it.Connection.KeyURL = "http://x/{nope}" })
		h.seed(time.Hour)
		if err := h.m.SwapKey(ctx, "stored", "t1"); err == nil {
			t.Fatal("want an error")
		}
	})
}

func TestASwapFormThatCannotBeFilledIsRecordedAsFailedAndNothingIsSent(t *testing.T) {
	h := newHarness(t, func(it *spec.Integration) { it.Connection.Swap.Form["x"] = spec.Value{Literal: "{nope}"} })
	h.seed(time.Hour)
	if err := h.m.SwapKey(context.Background(), "stored", "t1"); err == nil || h.calls.Load() != 0 {
		t.Fatalf("err = %v calls = %d", err, h.calls.Load())
	}
	if h.row().KeySwap.State != store.KeySwapFailed {
		t.Errorf("state = %+v", h.row().KeySwap)
	}
}

func TestASwapWhoseAnswerNeverArrivedStaysMarkedAttempted(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Hour)
	h.srv.Close()
	if err := h.m.SwapKey(context.Background(), "stored", "t1"); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("err = %v", err)
	}
	if h.row().KeySwap.State != store.KeySwapAttempted {
		t.Errorf("state = %+v", h.row().KeySwap)
	}
	h.assertQuiet()
}

func TestAnAcceptedSwapWithNoKeyInTheAnswerStaysMarkedAttempted(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Hour)
	h.answer(200, `{}`)
	if err := h.m.SwapKey(context.Background(), "stored", "t1"); !errors.Is(err, ErrBadKeyResponse) {
		t.Fatalf("err = %v", err)
	}
	if h.row().KeySwap.State != store.KeySwapAttempted {
		t.Errorf("state = %+v", h.row().KeySwap)
	}
}

func TestSwapStoreFailures(t *testing.T) {
	ctx := context.Background()
	cases := map[string]struct {
		op  string
		nth int
	}{
		"recording the attempt":   {"swap", 1},
		"committing the attempt":  {"commit", 1},
		"locking for the result":  {"lock", 2},
		"writing the new key":     {"update", 1},
		"committing the new key":  {"commit", 2},
		"locking to open the key": {"lock", 1},
	}
	for name, tc := range cases {
		h := newHarness(t, nil)
		h.seed(time.Hour)
		h.st.failNth(tc.op, tc.nth)
		if err := h.m.SwapKey(ctx, "stored", "t1"); !errors.Is(err, errInjected) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// The refused path records its mark through the same lock and can fail the same ways.
	for _, tc := range []struct {
		op  string
		nth int
	}{{"lock", 2}, {"swap", 2}, {"commit", 2}} {
		h := newHarness(t, nil)
		h.seed(time.Hour)
		h.answer(500, ``)
		h.st.failNth(tc.op, tc.nth)
		err := h.m.SwapKey(ctx, "stored", "t1")
		var se *StatusError
		if !errors.Is(err, errInjected) || !errors.As(err, &se) {
			t.Errorf("%s %d on a refusal: err = %v", tc.op, tc.nth, err)
		}
	}
}

func TestRemoveClearsTheKeysAndKeepsTheRow(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Hour)
	if err := h.m.Remove(context.Background(), "stored", "t1"); err != nil {
		t.Fatal(err)
	}
	row := h.row()
	if row == nil || row.State != store.ConnectionRemoved || row.KeySealed != nil || row.RenewalSealed != nil || row.KeyExpiresAt != nil {
		t.Fatalf("row = %+v", row)
	}
	if _, err := h.m.Current(context.Background(), "stored", "t1"); !errors.Is(err, ErrRemoved) {
		t.Errorf("current err = %v", err)
	}
	if ok, _ := h.m.Has(context.Background(), "stored", "t1"); ok {
		t.Error("a removed tenant is still known")
	}
	if err := h.m.Remove(context.Background(), "stored", "t1"); err != nil {
		t.Errorf("removing twice = %v", err)
	}
}

func TestRemoveOfAnUnknownTenantOrIntegrationIsNotAnError(t *testing.T) {
	h := newHarness(t, nil)
	if err := h.m.Remove(context.Background(), "stored", "nobody"); err != nil {
		t.Errorf("unknown tenant = %v", err)
	}
	h.seed(time.Hour)
	h.m.set = func() *spec.Set { return nil }
	if err := h.m.Remove(context.Background(), "stored", "t1"); err != nil {
		t.Errorf("integration left the manifest = %v", err)
	}
}

func TestRemoveStoreFailures(t *testing.T) {
	for _, op := range []string{"lock", "remove", "commit"} {
		h := newHarness(t, nil)
		h.seed(time.Hour)
		h.st.failNth(op, 1)
		if err := h.m.Remove(context.Background(), "stored", "t1"); !errors.Is(err, errInjected) {
			t.Errorf("%s: err = %v", op, err)
		}
		if h.row().State != store.ConnectionActive {
			t.Errorf("%s: the row changed", op)
		}
	}
}

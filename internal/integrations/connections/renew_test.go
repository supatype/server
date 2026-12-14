package connections

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

func renewNow(t *testing.T, h *harness) RenewReport {
	t.Helper()
	rep, err := h.m.RenewDue(context.Background())
	if err != nil {
		t.Fatalf("RenewDue: %v", err)
	}
	return rep
}

func TestRenewalHappensBeforeExpiryWithTheRenewalKey(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(5 * time.Minute)
	rep := renewNow(t, h)
	if rep.Renewed != 1 || h.calls.Load() != 1 {
		t.Fatalf("report = %+v calls = %d", rep, h.calls.Load())
	}
	form := h.lastForm()
	if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != oldRenewal || form.Get("client_secret") != clientVal {
		t.Fatalf("the renew form is wrong: %v", form)
	}
	if form.Get("access_key") != oldKey {
		t.Fatalf("{key} in a renew form is not the access key: %v", form)
	}
	if h.current() != newKey {
		t.Error("the new key was not stored")
	}
	row := h.row()
	if !row.KeyExpiresAt.Equal(h.clock.Add(time.Hour)) || row.State != store.ConnectionActive {
		t.Errorf("row = %+v", row)
	}
	if strings.Contains(*row.KeySealed, newKey) || strings.Contains(*row.RenewalSealed, newRenewal) {
		t.Error("the renewed values are not sealed")
	}
	opened, err := h.m.cipher.Open(row.ID, PurposeRenewal, *row.RenewalSealed)
	if err != nil || string(opened) != newRenewal {
		t.Errorf("the new renewal key was not stored: %q, %v", opened, err)
	}
	h.assertQuiet()
}

func TestAKeyNotYetNearExpiryIsLeftAlone(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(2 * time.Hour)
	rep := renewNow(t, h)
	if rep != (RenewReport{}) || h.calls.Load() != 0 {
		t.Fatalf("report = %+v calls = %d", rep, h.calls.Load())
	}
}

func TestTheMarginDefaultsWhenTheDefinitionNamesNone(t *testing.T) {
	h := newHarness(t, func(it *spec.Integration) { it.Connection.Renew.BeforeSeconds = 0 })
	h.seed(DefaultRenewMargin - time.Minute)
	if rep := renewNow(t, h); rep.Renewed != 1 {
		t.Fatalf("report = %+v", rep)
	}
	h2 := newHarness(t, func(it *spec.Integration) { it.Connection.Renew.BeforeSeconds = 0 })
	h2.seed(DefaultRenewMargin + time.Minute)
	if rep := renewNow(t, h2); rep.Renewed != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestAnAnswerWithNoNewRenewalKeepsTheOldOne(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	h.answer(200, `{"access_token":"`+newKey+`","expires_in":60}`)
	renewNow(t, h)
	row := h.row()
	opened, err := h.m.cipher.Open(row.ID, PurposeRenewal, *row.RenewalSealed)
	if err != nil || string(opened) != oldRenewal {
		t.Fatalf("renewal = %q, %v", opened, err)
	}
}

func TestAListedFinalStatusMarksNeedsReauth(t *testing.T) {
	for _, status := range []int{400, 401} {
		h := newHarness(t, nil)
		h.seed(time.Minute)
		h.answer(status, `{"error":"`+oldRenewal+`"}`)
		rep := renewNow(t, h)
		if rep.Reauth != 1 || h.row().State != store.ConnectionNeedsReauth {
			t.Fatalf("status %d: report = %+v state = %s", status, rep, h.row().State)
		}
		if _, err := h.m.Current(context.Background(), "stored", "t1"); !errors.Is(err, ErrNeedsReauth) {
			t.Errorf("status %d: current err = %v", status, err)
		}
		if again := renewNow(t, h); again != (RenewReport{}) || h.calls.Load() != 1 {
			t.Errorf("status %d: a connection needing the owner was tried again: %+v", status, again)
		}
		h.assertQuiet()
	}
}

func TestAStatusNotListedIsNeverFinalAndRetriesWithBackoff(t *testing.T) {
	for _, status := range []int{403, 404, 429, 500, 502, 503} {
		h := newHarness(t, nil)
		h.seed(time.Minute)
		h.answer(status, `down`)
		if rep := renewNow(t, h); rep.Retrying != 1 || h.row().State != store.ConnectionActive {
			t.Fatalf("status %d: report = %+v state = %s", status, rep, h.row().State)
		}
		if h.current() != oldKey {
			t.Errorf("status %d: the tenant was cut off from its key", status)
		}
		// Inside the backoff nothing is sent.
		h.clock = h.clock.Add(30 * time.Second)
		if rep := renewNow(t, h); rep.Skipped != 1 || h.calls.Load() != 1 {
			t.Fatalf("status %d: inside the backoff: report = %+v calls = %d", status, rep, h.calls.Load())
		}
		// After it, the next try goes out and can succeed.
		h.clock = h.clock.Add(2 * time.Minute)
		h.answer(200, goodAnswer)
		if rep := renewNow(t, h); rep.Renewed != 1 || h.calls.Load() != 2 {
			t.Fatalf("status %d: after the backoff: report = %+v calls = %d", status, rep, h.calls.Load())
		}
		if h.current() != newKey {
			t.Errorf("status %d: the retry did not store the key", status)
		}
		h.assertQuiet()
	}
}

func TestANetworkFailureIsRetriedNotFinal(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	h.srv.Close()
	if rep := renewNow(t, h); rep.Retrying != 1 || h.row().State != store.ConnectionActive {
		t.Fatalf("report = %+v", rep)
	}
	h.assertQuiet()
}

func TestAnAnswerWithNoKeyIsRetriedNotFinal(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	h.answer(200, `{"unexpected":true}`)
	if rep := renewNow(t, h); rep.Retrying != 1 || h.current() != oldKey {
		t.Fatalf("report = %+v", rep)
	}
	h.assertQuiet()
}

func TestTheBackoffDoublesAndIsCapped(t *testing.T) {
	b := backoffTable{next: map[string]retryState{}}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for i, d := range want {
		b.fail("k", now)
		if got := b.next["k"].next.Sub(now); got != d {
			t.Errorf("failure %d: delay = %v, want %v", i+1, got, d)
		}
	}
	for range 40 {
		b.fail("k", now)
	}
	if got := b.next["k"].next.Sub(now); got != backoffMax {
		t.Errorf("delay after many failures = %v", got)
	}
	b.clear("k")
	if b.waiting("k", now) {
		t.Error("a cleared connection still waits")
	}
}

// Two replicas (here, two passes) see the same due row. The one that takes the lock calls the outside
// service; the other skips the row, so the call happens once.
func TestTwoConcurrentRenewalsMakeOneCall(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	entered, release := make(chan struct{}), make(chan struct{})
	h.handle = func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		_, _ = w.Write([]byte(goodAnswer))
	}
	first := make(chan RenewReport, 1)
	go func() {
		rep, _ := h.m.RenewDue(context.Background())
		first <- rep
	}()
	<-entered
	second := renewNow(t, h)
	close(release)
	if got := <-first; got.Renewed != 1 {
		t.Errorf("first pass = %+v", got)
	}
	if second.Skipped != 1 || second.Renewed != 0 {
		t.Errorf("second pass = %+v", second)
	}
	if h.calls.Load() != 1 {
		t.Errorf("the outside service was called %d times, want 1", h.calls.Load())
	}
}

func TestARowRenewedBetweenTheListAndTheLockIsNotRenewedAgain(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	far := h.clock.Add(time.Hour)
	// The list is read first; the row then changes before the lock is taken.
	h.m.store = &racingStore{fakeStore: h.st, between: func() {
		h.st.mu.Lock()
		h.st.rows["stored|t1"].KeyExpiresAt = &far
		h.st.mu.Unlock()
	}}
	if rep := renewNow(t, h); rep.Skipped != 1 || h.calls.Load() != 0 {
		t.Fatalf("report = %+v calls = %d", rep, h.calls.Load())
	}
}

// racingStore runs a hook between listing the due rows and locking one.
type racingStore struct {
	*fakeStore
	between func()
}

func (r *racingStore) DueConnections(ctx context.Context, q store.DueQuery) ([]store.ConnectionRef, error) {
	refs, err := r.fakeStore.DueConnections(ctx, q)
	r.between()
	return refs, err
}

func TestRowsThatAreNotRenewable(t *testing.T) {
	cases := map[string]func(*store.Connection){
		"removed":      func(r *store.Connection) { r.State = store.ConnectionRemoved },
		"needs reauth": func(r *store.Connection) { r.State = store.ConnectionNeedsReauth },
		"swap running": func(r *store.Connection) {
			r.KeySwap = &store.KeySwap{State: store.KeySwapAttempted, AttemptedAt: time.Date(2026, 12, 12, 9, 59, 0, 0, time.UTC)}
		},
		"static": func(r *store.Connection) { r.KeyKind = "static" },
	}
	for name, mutate := range cases {
		h := newHarness(t, nil)
		h.seed(time.Minute)
		mutate(h.row())
		if rep := renewNow(t, h); rep != (RenewReport{}) || h.calls.Load() != 0 {
			t.Errorf("%s: report = %+v calls = %d", name, rep, h.calls.Load())
		}
		// Straight to the lock-time check too, as if the list had still shown the row.
		if h.m.stillDue(h.row(), h.m.set().Integrations["stored"].Connection.Renew) {
			t.Errorf("%s: stillDue says the row is due", name)
		}
	}
}

// An abandoned swap of an integration that declares one asks the owner to connect again (decision 17):
// the old key may already be dead, so it is neither renewed nor swapped again.
func TestAnAbandonedSwapAsksForANewSignInInsteadOfRenewing(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	h.row().KeySwap = &store.KeySwap{State: store.KeySwapAttempted, AttemptedAt: h.clock.Add(-time.Hour)}
	if rep := renewNow(t, h); rep.Renewed != 0 || rep.SwapInterrupted != 1 || h.calls.Load() != 0 {
		t.Fatalf("report = %+v calls = %d", rep, h.calls.Load())
	}
	if h.row().State != store.ConnectionNeedsReauth {
		t.Fatalf("state = %q, want needs_reauth", h.row().State)
	}
}

// A swap record left on an integration that declares no swap does not block renewal forever.
func TestAnAbandonedSwapOfAnIntegrationWithNoSwapDoesNotBlockRenewal(t *testing.T) {
	h := newHarness(t, func(it *spec.Integration) { it.Connection.Swap = nil })
	h.seed(time.Minute)
	h.row().KeySwap = &store.KeySwap{State: store.KeySwapAttempted, AttemptedAt: h.clock.Add(-time.Hour)}
	if rep := renewNow(t, h); rep.Renewed != 1 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestKeepAliveRenewsAKeyThatIsNotNearExpiry(t *testing.T) {
	h := newHarness(t, func(it *spec.Integration) { it.Connection.Renew.KeepAliveSeconds = 3600 })
	h.seed(24 * time.Hour)
	old := h.clock.Add(-2 * time.Hour)
	h.row().LastRenewedAt = &old
	if rep := renewNow(t, h); rep.Renewed != 1 {
		t.Fatalf("a stale renewal key was not kept alive: %+v", rep)
	}
	fresh := h.clock.Add(-time.Minute)
	h.row().LastRenewedAt = &fresh
	h.row().KeyExpiresAt = ptr(h.clock.Add(24 * time.Hour))
	if rep := renewNow(t, h); rep.Renewed != 0 || h.calls.Load() != 1 {
		t.Fatalf("a freshly renewed key was renewed again: %+v", rep)
	}
	// A row with neither an expiry nor a renewal time is never due.
	h.row().KeyExpiresAt, h.row().LastRenewedAt = nil, nil
	if h.m.stillDue(h.row(), h.m.set().Integrations["stored"].Connection.Renew) {
		t.Error("a row with no times is due")
	}
}

func TestNoRenewalSecret(t *testing.T) {
	t.Run("a key still working waits", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seed(time.Minute)
		h.row().RenewalSealed = nil
		if rep := renewNow(t, h); rep.Retrying != 1 || h.row().State != store.ConnectionActive || h.calls.Load() != 0 {
			t.Fatalf("report = %+v", rep)
		}
	})
	t.Run("an expired key needs the owner", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seed(-time.Minute)
		empty := ""
		h.row().RenewalSealed = &empty
		if rep := renewNow(t, h); rep.Reauth != 1 || h.row().State != store.ConnectionNeedsReauth {
			t.Fatalf("report = %+v", rep)
		}
	})
	t.Run("a renewal key that cannot be opened is never final", func(t *testing.T) {
		h := newHarness(t, nil)
		h.seed(-time.Minute)
		other := testKey(9)
		h.m.cipher = mustCipher(t, "k9", other, map[string]string{"k9": other})
		if rep := renewNow(t, h); rep.Retrying != 1 || h.row().State != store.ConnectionActive {
			t.Fatalf("report = %+v", rep)
		}
	})
}

func TestRenewalConfigurationProblemsRetryAndNeverCutOff(t *testing.T) {
	cases := map[string]func(*spec.Integration){
		"no keyUrl":                func(it *spec.Integration) { it.Connection.KeyURL = "" },
		"unknown placeholder":      func(it *spec.Integration) { it.Connection.KeyURL = "http://x/{nope}" },
		"unknown form placeholder": func(it *spec.Integration) { it.Connection.Renew.Form["x"] = spec.Value{Literal: "{nope}"} },
		"tenant outside pattern":   func(it *spec.Integration) { it.TenantPattern = `[0-9]+` },
	}
	for name, tweak := range cases {
		h := newHarness(t, tweak)
		h.seed(time.Minute)
		if rep := renewNow(t, h); rep.Retrying != 1 || h.row().State != store.ConnectionActive || h.calls.Load() != 0 {
			t.Errorf("%s: report = %+v", name, rep)
		}
	}
}

func TestAnAccessKeyThatIsMissingOrCannotBeOpenedRetriesAndSendsNothing(t *testing.T) {
	wrongPurpose := func(h *harness) {
		row := h.row()
		sealed, err := h.m.cipher.Seal(row.ID, PurposeRenewal, []byte(oldKey))
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		row.KeySealed = &sealed
	}
	cases := map[string]func(*harness){
		"no access key":     func(h *harness) { h.row().KeySealed = nil },
		"an unopenable key": wrongPurpose,
	}
	for name, plant := range cases {
		h := newHarness(t, nil)
		h.seed(time.Minute)
		plant(h)
		if rep := renewNow(t, h); rep.Retrying != 1 || h.row().State != store.ConnectionActive || h.calls.Load() != 0 {
			t.Errorf("%s: report = %+v calls = %d", name, rep, h.calls.Load())
		}
	}
}

func TestStoreFailuresAreRetriedAndNeverFinal(t *testing.T) {
	for _, op := range []string{"lock", "update", "commit"} {
		h := newHarness(t, nil)
		h.seed(time.Minute)
		h.st.failNth(op, 1)
		rep := renewNow(t, h)
		if rep.Retrying != 1 || h.current() != oldKey {
			t.Errorf("%s failing: report = %+v", op, rep)
		}
	}
	// Marking needs_reauth can fail at either step; the connection then stays as it was.
	for _, op := range []string{"state", "commit"} {
		h := newHarness(t, nil)
		h.seed(time.Minute)
		h.answer(401, ``)
		h.st.failNth(op, 1)
		if rep := renewNow(t, h); rep.Retrying != 1 || h.row().State != store.ConnectionActive {
			t.Errorf("%s failing while marking: report = %+v state = %s", op, rep, h.row().State)
		}
	}
	h := newHarness(t, nil)
	h.seed(time.Minute)
	h.st.failNth("due", 1)
	if _, err := h.m.RenewDue(context.Background()); !errors.Is(err, errInjected) {
		t.Errorf("a failed listing = %v", err)
	}
}

func TestEncryptionOffRetriesAndKeepsTheOldKey(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	cipher := h.m.cipher
	// Opening must still work for the renewal key, so only sealing is off: swap the cipher after the
	// renewal key is read by making the new one refuse writes but share the key list.
	readOnly, err := NewCipher("", "", cipher.keys.Load().decrypt)
	if err != nil {
		t.Fatal(err)
	}
	h.m.cipher = readOnly
	if rep := renewNow(t, h); rep.Retrying != 1 {
		t.Fatalf("report = %+v", rep)
	}
	h.m.cipher = cipher
	if h.current() != oldKey {
		t.Error("the stored key changed")
	}
	h.assertQuiet()
}

func TestRenewDueIsQuietWithoutAConnectionBlock(t *testing.T) {
	h := newHarness(t, func(it *spec.Integration) { it.Connection.Renew = nil })
	h.seed(time.Minute)
	if rep := renewNow(t, h); rep != (RenewReport{}) {
		t.Errorf("report = %+v", rep)
	}
	h.m.set = func() *spec.Set { return nil }
	if rep := renewNow(t, h); rep != (RenewReport{}) {
		t.Errorf("report with no manifest = %+v", rep)
	}
	hStatic := newHarness(t, func(it *spec.Integration) { it.Connection.Obtain = "static" })
	hStatic.seed(time.Minute)
	if rep := renewNow(t, hStatic); rep != (RenewReport{}) {
		t.Errorf("a static connection was renewed: %+v", rep)
	}
}

func TestRenewDueStopsWhenTheContextEnds(t *testing.T) {
	h := newHarness(t, nil)
	h.seed(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rep, err := h.m.RenewDue(ctx)
	if err != nil || rep.Renewed != 0 || h.calls.Load() != 0 {
		t.Fatalf("report = %+v err = %v", rep, err)
	}
}

func TestRenewalMovesOnePastAMissingRow(t *testing.T) {
	h := newHarness(t, nil)
	if o := h.m.renewOne(context.Background(), h.m.set().Integrations["stored"], "nobody"); o != outcomeSkipped {
		t.Errorf("outcome = %v", o)
	}
}

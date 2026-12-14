package connections

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

var errInjected = errors.New("injected failure")

// injected makes the nth call of an operation of the fake store fail (1 is the first). The
// operations are due, lock, update, state, swap, remove and commit.
type injected struct {
	failOn map[string]int
	counts map[string]int
}

func (f *fakeStore) failNth(op string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inj.failOn == nil {
		f.inj.failOn = map[string]int{}
		f.inj.counts = map[string]int{}
	}
	f.inj.failOn[op] = n
}

// failLocked counts a call of op and reports an injected failure. The caller holds f.mu.
func (f *fakeStore) failLocked(op string) error {
	if f.inj.failOn == nil {
		return nil
	}
	f.inj.counts[op]++
	if f.inj.failOn[op] == f.inj.counts[op] {
		return errInjected
	}
	return nil
}

func (f *fakeStore) fail(op string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failLocked(op)
}

func (f *fakeStore) DueConnections(_ context.Context, q store.DueQuery) ([]store.ConnectionRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failLocked("due"); err != nil {
		return nil, err
	}
	var out []store.ConnectionRef
	for _, r := range f.rows {
		if r.Integration != q.Integration || r.State != store.ConnectionActive || r.KeyKind == "static" {
			continue
		}
		if sw := r.KeySwap; sw != nil && sw.State == store.KeySwapAttempted && !sw.AttemptedAt.Before(q.SwapStaleBefore) {
			continue
		}
		byExpiry := r.KeyExpiresAt != nil && !r.KeyExpiresAt.After(q.ExpiresBefore)
		byKeepAlive := q.KeptBefore != nil && r.LastRenewedAt != nil && !r.LastRenewedAt.After(*q.KeptBefore)
		sw := r.KeySwap
		bySwap := q.Swap && sw != nil && sw.State == store.KeySwapAttempted ||
			q.Swap && r.KeyExpiresAt == nil && (sw == nil || sw.State != store.KeySwapDone)
		if byExpiry || byKeepAlive || bySwap {
			out = append(out, store.ConnectionRef{Integration: r.Integration, Tenant: r.Tenant})
		}
	}
	return out, nil
}

func (f *fakeStore) LockConnection(_ context.Context, integration, tenant string, wait bool) (store.ConnectionLock, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failLocked("lock"); err != nil {
		return nil, err
	}
	key := integration + "|" + tenant
	if _, ok := f.rows[key]; !ok {
		return nil, store.ErrNoConnection
	}
	for f.held[key] {
		if !wait {
			return nil, store.ErrConnectionLocked
		}
		f.cond.Wait()
	}
	f.held[key] = true
	return &fakeLock{f: f, key: key, row: *f.rows[key]}, nil
}

type fakeLock struct {
	f    *fakeStore
	key  string
	row  store.Connection
	done bool
}

func (l *fakeLock) Row() *store.Connection { return &l.row }

func (l *fakeLock) Update(_ context.Context, u store.ConnectionUpdate) error {
	if err := l.f.fail("update"); err != nil {
		return err
	}
	l.row.KeySealed, l.row.KeyExpiresAt, l.row.KeyID = u.Sealed.Key, u.KeyExpiresAt, u.Sealed.KeyID
	if u.Scopes != nil {
		l.row.Scopes = u.Scopes
	}
	if u.Sealed.Renewal != nil {
		l.row.RenewalSealed, l.row.RenewalExpiresAt = u.Sealed.Renewal, u.RenewalExpiresAt
	}
	if u.KeySwap != nil {
		sw := *u.KeySwap
		l.row.KeySwap = &sw
	}
	now := time.Now()
	l.row.LastRenewedAt = &now
	return nil
}

func (l *fakeLock) SetState(_ context.Context, state string) error {
	if err := l.f.fail("state"); err != nil {
		return err
	}
	l.row.State = state
	return nil
}

func (l *fakeLock) SetKeySwap(_ context.Context, swap store.KeySwap) error {
	if err := l.f.fail("swap"); err != nil {
		return err
	}
	l.row.KeySwap = &swap
	return nil
}

func (l *fakeLock) Remove(_ context.Context) error {
	if err := l.f.fail("remove"); err != nil {
		return err
	}
	l.row.State, l.row.KeySealed, l.row.RenewalSealed = store.ConnectionRemoved, nil, nil
	l.row.KeyExpiresAt, l.row.RenewalExpiresAt, l.row.KeyID = nil, nil, nil
	return nil
}

func (l *fakeLock) Commit(_ context.Context) error {
	if err := l.f.fail("commit"); err != nil {
		return err
	}
	l.f.mu.Lock()
	defer l.f.mu.Unlock()
	cp := l.row
	l.f.rows[l.key] = &cp
	l.release()
	return nil
}

func (l *fakeLock) Rollback(_ context.Context) {
	l.f.mu.Lock()
	defer l.f.mu.Unlock()
	l.release()
}

// release gives the row back once. The caller holds f.mu.
func (l *fakeLock) release() {
	if l.done {
		return
	}
	l.done = true
	delete(l.f.held, l.key)
	l.f.cond.Broadcast()
}

// The values the tests plant. They are what must never reach a log line.
const (
	oldKey     = "old_key_value_0001"
	oldRenewal = "old_renewal_value_0001"
	newKey     = "new_key_value_0002"
	newRenewal = "new_renewal_value_0002"
	clientVal  = "client_value_0003"
	exchangeIn = "subject_value_0004"
)

const goodAnswer = `{"access_token":"` + newKey + `","expires_in":3600,"refresh_token":"` + newRenewal +
	`","refresh_token_expires_in":7776000,"scope":"read write"}`

// harness is a manager over the fake store, talking to a fake outside service.
type harness struct {
	t      *testing.T
	st     *fakeStore
	m      *Manager
	srv    *httptest.Server
	hook   *logtest.Hook
	clock  time.Time
	calls  atomic.Int32
	mu     sync.Mutex
	forms  []url.Values
	status int
	body   string
	handle func(w http.ResponseWriter, r *http.Request)
}

func newHarness(t *testing.T, tweak func(*spec.Integration)) *harness {
	t.Helper()
	h := &harness{t: t, st: newFakeStore(), clock: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC), status: 200, body: goodAnswer}
	h.srv = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.srv.Close)
	it := spec.Integration{
		Name: "stored", TenantPattern: `[a-z0-9]+`,
		Connection: &spec.Connection{
			Obtain: "token-exchange",
			KeyURL: h.srv.URL + "/token",
			Exchange: &spec.Form{Form: map[string]spec.Value{
				"grant_type":    {Literal: "exchange"},
				"subject_token": {Literal: "{subjectToken}"},
				"account":       {Literal: "{tenant}"},
				"client_secret": {Secret: &spec.SecretRef{Env: []string{"CLIENT_SECRET"}}},
			}},
			Renew: &spec.Renew{
				Form: map[string]spec.Value{
					"grant_type":    {Literal: "refresh_token"},
					"refresh_token": {Literal: "{renewalKey}"},
					"access_key":    {Literal: "{key}"},
					"client_secret": {Secret: &spec.SecretRef{Env: []string{"CLIENT_SECRET"}}},
				},
				BeforeSeconds: 600, FinalStatus: []int{400, 401},
			},
			Swap: &spec.Form{Form: map[string]spec.Value{"grant_type": {Literal: "swap"}, "old_key": {Literal: "{key}"}}},
		},
	}
	if tweak != nil {
		tweak(&it)
	}
	set := &spec.Set{Integrations: map[string]spec.Integration{"stored": it}}
	h.m = NewManager(h.st, onCipher(t), func() *spec.Set { return set }, mapSecrets{"CLIENT_SECRET": clientVal}).
		WithClock(func() time.Time { return h.clock })
	logger, hook := logtest.NewNullLogger()
	h.m.log = logrus.NewEntry(logger)
	h.hook = hook
	return h
}

func (h *harness) serve(w http.ResponseWriter, r *http.Request) {
	h.calls.Add(1)
	_ = r.ParseForm()
	h.mu.Lock()
	h.forms = append(h.forms, r.PostForm)
	handle, status, body := h.handle, h.status, h.body
	h.mu.Unlock()
	if handle != nil {
		handle(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func (h *harness) answer(status int, body string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.status, h.body, h.handle = status, body, nil
}

func (h *harness) lastForm() url.Values {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.forms) == 0 {
		h.t.Fatal("the outside service was never called")
	}
	return h.forms[len(h.forms)-1]
}

// seed stores a key for tenant t1 that expires in expiresIn.
func (h *harness) seed(expiresIn time.Duration) *store.Connection {
	h.t.Helper()
	exp := h.clock.Add(expiresIn)
	row, err := h.m.Save(context.Background(), SaveRequest{
		Integration: "stored", Tenant: "t1", KeyKind: "token-exchange",
		Key: oldKey, Renewal: oldRenewal, KeyExpiresAt: &exp,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return row
}

func (h *harness) row() *store.Connection {
	h.st.mu.Lock()
	defer h.st.mu.Unlock()
	return h.st.rows["stored|t1"]
}

func (h *harness) current() string {
	h.t.Helper()
	k, err := h.m.Current(context.Background(), "stored", "t1")
	if err != nil {
		h.t.Fatalf("current: %v", err)
	}
	return k.Value
}

// assertQuiet fails when any log line holds a key, a renewal secret, a client value or a body.
func (h *harness) assertQuiet() {
	h.t.Helper()
	for _, e := range h.hook.AllEntries() {
		text := e.Message
		for k, v := range e.Data {
			text += " " + k + "=" + fmt.Sprint(v)
		}
		for _, banned := range []string{oldKey, oldRenewal, newKey, newRenewal, clientVal, exchangeIn, "access_token"} {
			if strings.Contains(text, banned) {
				h.t.Errorf("a log line holds %q: %s", banned, text)
			}
		}
	}
}

// MergeSessionValues adds values to a row, as the real store does.
func (f *fakeStore) MergeSessionValues(_ context.Context, integration, tenant string, values map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failLocked("merge"); err != nil {
		return err
	}
	r, ok := f.rows[integration+"|"+tenant]
	if !ok {
		return store.ErrNoConnection
	}
	if r.SessionValues == nil {
		r.SessionValues = map[string]any{}
	}
	for name, v := range values {
		r.SessionValues[name] = v
	}
	return nil
}

// ActiveTenantsHolding finds active rows holding name = value, compared as text, two at most and in
// tenant order, as the real store does.
func (f *fakeStore) ActiveTenantsHolding(_ context.Context, integration, name, value string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.failLocked("holding"); err != nil {
		return nil, err
	}
	var tenants []string
	for _, r := range f.rows {
		if v, ok := r.SessionValues[name]; ok && r.Integration == integration && r.State == store.ConnectionActive && fmt.Sprint(v) == value {
			tenants = append(tenants, r.Tenant)
		}
	}
	sort.Strings(tenants)
	return tenants[:min(len(tenants), 2)], nil
}

// lockHookStore runs a hook before the nth LockConnection reaches the fake store, so a test can change
// a row between two reads of it, as another replica would.
type lockHookStore struct {
	*fakeStore
	nth   int
	calls int
	hook  func()
}

func (s *lockHookStore) LockConnection(ctx context.Context, integration, tenant string, wait bool) (store.ConnectionLock, error) {
	s.calls++
	if s.calls == s.nth {
		s.hook()
	}
	return s.fakeStore.LockConnection(ctx, integration, tenant, wait)
}

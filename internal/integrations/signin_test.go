package integrations

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/proxy"
)

const subjectSecret = "subject-token-secret-value"

// fakeKeys records the sign-in's calls to the connection manager.
type fakeKeys struct {
	current   error
	obtainErr error
	obtained  []string

	// values are the session values the connection holds; readErr and saveErr fail the two calls.
	values  map[string]any
	readErr error
	saveErr error
	saved   []map[string]any
}

func (f *fakeKeys) SessionValues(context.Context, string, string) (map[string]any, error) {
	return f.values, f.readErr
}

func (f *fakeKeys) SaveSessionValues(_ context.Context, _, _ string, values map[string]any) error {
	f.saved = append(f.saved, values)
	return f.saveErr
}

func (f *fakeKeys) Current(context.Context, string, string) (connections.Key, error) {
	return connections.Key{Value: "stored-key"}, f.current
}

func (f *fakeKeys) ObtainOnSignIn(_ context.Context, integration, tenant, token string) error {
	f.obtained = append(f.obtained, integration+"|"+tenant+"|"+token)
	return f.obtainErr
}

// fakeCalls records the session lookup requests and answers them.
type fakeCalls struct {
	status int
	body   string
	err    error
	reqs   []spec.RequestSpec
}

func (f *fakeCalls) do(_ context.Context, _, _ string, req spec.RequestSpec, _ map[string]string) (*pacing.Response, error) {
	f.reqs = append(f.reqs, req)
	if f.err != nil {
		return nil, f.err
	}
	return &pacing.Response{Status: f.status, Body: []byte(f.body)}, nil
}

func signInIntegration(obtain string, session *spec.Session) spec.Integration {
	return spec.Integration{
		Name: "acme",
		SignIn: &spec.SignIn{
			Verify: spec.Verify{Alg: "RS256", JWKSURL: "https://example.test/keys"},
			Issuer: "https://*.example.test", Subject: []string{"sub"},
			SessionLifetimeSeconds: 3600, LeewaySeconds: 30,
		},
		Connection: &spec.Connection{
			Obtain: obtain, BaseURL: "https://example.test/api", Session: session,
		},
	}
}

func accountSession() *spec.Session {
	return &spec.Session{
		Request: spec.RequestSpec{Path: "/account"},
		Claims:  map[string]string{"app_metadata.account_id": "account.id"},
	}
}

// boundSignIn is a hook over one integration and the given fakes.
func boundSignIn(it spec.Integration, keys *fakeKeys, calls *fakeCalls, ready bool) *SignIn {
	k := NewSignIn()
	k.src.Store(&signInSource{
		set: func() *spec.Set { return &spec.Set{Integrations: map[string]spec.Integration{it.Name: it}} },
		ready: func() (keyStore, callFunc, bool) {
			return keys, calls.do, ready
		},
	})
	return k
}

func manifestOf(it spec.Integration) func() *proxy.RouteManifest {
	m := &proxy.RouteManifest{Integrations: map[string]spec.Integration{it.Name: it}}
	return func() *proxy.RouteManifest { return m }
}

func TestAnUnboundHookDoesNothing(t *testing.T) {
	k := NewSignIn()
	if err := k.ObtainOnSignIn(context.Background(), "acme", "one", "tok"); err != nil {
		t.Fatalf("an unbound hook should do nothing: %v", err)
	}
	if got, err := k.SessionValues(context.Background(), "acme", "one", nil); got != nil || err != nil {
		t.Fatalf("an unbound hook should find nothing: %v %v", got, err)
	}
}

func TestObtainIsCalledOnceForATokenExchangeConnection(t *testing.T) {
	keys := &fakeKeys{current: connections.ErrNoConnection}
	k := boundSignIn(signInIntegration("token-exchange", nil), keys, &fakeCalls{}, true)
	if err := k.ObtainOnSignIn(context.Background(), "acme", "one", subjectSecret); err != nil {
		t.Fatal(err)
	}
	if len(keys.obtained) != 1 || keys.obtained[0] != "acme|one|"+subjectSecret {
		t.Fatalf("want one obtain for tenant one, got %v", keys.obtained)
	}
}

func TestObtainIsRetriedForAConnectionThatNeedsTheOwnerOrWasRemoved(t *testing.T) {
	for _, current := range []error{connections.ErrNeedsReauth, connections.ErrRemoved} {
		keys := &fakeKeys{current: current}
		k := boundSignIn(signInIntegration("token-exchange", nil), keys, &fakeCalls{}, true)
		if err := k.ObtainOnSignIn(context.Background(), "acme", "one", "tok"); err != nil || len(keys.obtained) != 1 {
			t.Errorf("%v: want one obtain and no error, got %v %v", current, keys.obtained, err)
		}
	}
}

func TestObtainIsNotCalledWhenTheTenantHoldsAKey(t *testing.T) {
	keys := &fakeKeys{}
	k := boundSignIn(signInIntegration("token-exchange", nil), keys, &fakeCalls{}, true)
	if err := k.ObtainOnSignIn(context.Background(), "acme", "one", "tok"); err != nil || len(keys.obtained) != 0 {
		t.Fatalf("a held key needs no call: %v %v", keys.obtained, err)
	}
}

func TestObtainIsNotCalledForOtherConnectionsOrIntegrations(t *testing.T) {
	noSignIn := signInIntegration("token-exchange", nil)
	noSignIn.SignIn = nil
	noConnection := signInIntegration("token-exchange", nil)
	noConnection.Connection = nil
	for name, it := range map[string]spec.Integration{
		"static":        signInIntegration("static", nil),
		"oauth-code":    signInIntegration("oauth-code", nil),
		"no sign-in":    noSignIn,
		"no connection": noConnection,
	} {
		keys := &fakeKeys{current: connections.ErrNoConnection}
		k := boundSignIn(it, keys, &fakeCalls{}, true)
		if err := k.ObtainOnSignIn(context.Background(), "acme", "one", "tok"); err != nil || len(keys.obtained) != 0 {
			t.Errorf("%s: want no call, got %v %v", name, keys.obtained, err)
		}
	}
	keys := &fakeKeys{current: connections.ErrNoConnection}
	k := boundSignIn(signInIntegration("token-exchange", nil), keys, &fakeCalls{}, true)
	if err := k.ObtainOnSignIn(context.Background(), "other", "one", "tok"); err != nil || len(keys.obtained) != 0 {
		t.Errorf("an unknown integration should be left alone: %v %v", keys.obtained, err)
	}
}

func TestObtainReportsAFailureForTheCallerToLog(t *testing.T) {
	boom := errors.New("outside service refused")
	keys := &fakeKeys{current: connections.ErrNoConnection, obtainErr: boom}
	k := boundSignIn(signInIntegration("token-exchange", nil), keys, &fakeCalls{}, true)
	if err := k.ObtainOnSignIn(context.Background(), "acme", "one", "tok"); !errors.Is(err, boom) {
		t.Fatalf("want the obtain failure, got %v", err)
	}
	other := errors.New("could not open the key")
	keys = &fakeKeys{current: other}
	k = boundSignIn(signInIntegration("token-exchange", nil), keys, &fakeCalls{}, true)
	if err := k.ObtainOnSignIn(context.Background(), "acme", "one", "tok"); !errors.Is(err, other) || len(keys.obtained) != 0 {
		t.Fatalf("an unreadable key is reported, not replaced: %v %v", err, keys.obtained)
	}
	k = boundSignIn(signInIntegration("token-exchange", nil), keys, &fakeCalls{}, false)
	if err := k.ObtainOnSignIn(context.Background(), "acme", "one", "tok"); !errors.Is(err, errNotReady) {
		t.Fatalf("a store that is not ready is reported: %v", err)
	}
}

func TestSessionValuesAreReadFromTheLookupAnswer(t *testing.T) {
	calls := &fakeCalls{status: 200, body: `{"account":{"id":"1234"}}`}
	k := boundSignIn(signInIntegration("token-exchange", accountSession()), &fakeKeys{}, calls, true)
	got, err := k.SessionValues(context.Background(), "acme", "one", map[string]any{"other": 1})
	if err != nil {
		t.Fatal(err)
	}
	if got["account_id"] != "1234" || len(got) != 1 {
		t.Fatalf("want account_id 1234, got %v", got)
	}
	if len(calls.reqs) != 1 || calls.reqs[0].Method != http.MethodGet || calls.reqs[0].Path != "/account" {
		t.Fatalf("want one GET /account, got %+v", calls.reqs)
	}
}

func TestSessionValuesMakeNoCallWhenTheUserAndTheConnectionHoldThem(t *testing.T) {
	calls := &fakeCalls{status: 200, body: `{}`}
	keys := &fakeKeys{values: map[string]any{"account_id": "1234"}}
	k := boundSignIn(signInIntegration("token-exchange", accountSession()), keys, calls, true)
	got, err := k.SessionValues(context.Background(), "acme", "one", map[string]any{"account_id": "1234"})
	if len(got) != 0 || err != nil || len(calls.reqs) != 0 || len(keys.saved) != 0 {
		t.Fatalf("a held value needs no call: %v %v %d %v", got, err, len(calls.reqs), keys.saved)
	}
}

func TestTheLookupRunsWhenOnlyTheConnectionLacksTheValueAndSavesIt(t *testing.T) {
	calls := &fakeCalls{status: 200, body: `{"account":{"id":"1234"}}`}
	keys := &fakeKeys{}
	k := boundSignIn(signInIntegration("token-exchange", accountSession()), keys, calls, true)
	got, err := k.SessionValues(context.Background(), "acme", "one", map[string]any{"account_id": "1234"})
	if err != nil || len(got) != 0 {
		t.Fatalf("the user already holds it, so nothing is returned: %v %v", got, err)
	}
	if len(calls.reqs) != 1 || len(keys.saved) != 1 || keys.saved[0]["account_id"] != "1234" {
		t.Fatalf("want one lookup and the value saved: %d %v", len(calls.reqs), keys.saved)
	}
}

func TestTheLookupSavesWhatItFindsAndReturnsIt(t *testing.T) {
	calls := &fakeCalls{status: 200, body: `{"account":{"id":"1234"}}`}
	keys := &fakeKeys{}
	k := boundSignIn(signInIntegration("token-exchange", accountSession()), keys, calls, true)
	got, err := k.SessionValues(context.Background(), "acme", "one", nil)
	if err != nil || got["account_id"] != "1234" || len(keys.saved) != 1 || keys.saved[0]["account_id"] != "1234" {
		t.Fatalf("got %v %v saved %v", got, err, keys.saved)
	}
}

func TestAValueTheConnectionHoldsGoesToTheUserWithNoCall(t *testing.T) {
	calls := &fakeCalls{status: 200, body: `{}`}
	keys := &fakeKeys{values: map[string]any{"account_id": "1234"}}
	k := boundSignIn(signInIntegration("token-exchange", accountSession()), keys, calls, true)
	got, err := k.SessionValues(context.Background(), "acme", "one", nil)
	if err != nil || got["account_id"] != "1234" || len(got) != 1 {
		t.Fatalf("want the stored value: %v %v", got, err)
	}
	if len(calls.reqs) != 0 || len(keys.saved) != 0 {
		t.Fatalf("no call and no save expected: %d %v", len(calls.reqs), keys.saved)
	}
}

func twoValueSession() *spec.Session {
	return &spec.Session{
		Request: spec.RequestSpec{Path: "/account"},
		Claims: map[string]string{
			"app_metadata.account_id": "account.id",
			"app_metadata.plan":       "account.plan",
		},
	}
}

func TestOnlyTheValuesTheConnectionLacksAreLookedUp(t *testing.T) {
	calls := &fakeCalls{status: 200, body: `{"account":{"id":"other","plan":"pro"}}`}
	keys := &fakeKeys{values: map[string]any{"account_id": "1234"}}
	k := boundSignIn(signInIntegration("token-exchange", twoValueSession()), keys, calls, true)
	got, err := k.SessionValues(context.Background(), "acme", "one", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got["account_id"] != "1234" || got["plan"] != "pro" || len(got) != 2 {
		t.Fatalf("the stored id must win over the answer: %v", got)
	}
	if len(keys.saved) != 1 || len(keys.saved[0]) != 1 || keys.saved[0]["plan"] != "pro" {
		t.Fatalf("only the new value is saved: %v", keys.saved)
	}
}

func TestAValueTheUserHoldsIsNotReturnedAgain(t *testing.T) {
	calls := &fakeCalls{status: 200, body: `{"account":{"id":"1234","plan":"pro"}}`}
	keys := &fakeKeys{}
	k := boundSignIn(signInIntegration("token-exchange", twoValueSession()), keys, calls, true)
	got, err := k.SessionValues(context.Background(), "acme", "one", map[string]any{"plan": "pro"})
	if err != nil || got["account_id"] != "1234" || len(got) != 1 {
		t.Fatalf("only what the user lacks comes back: %v %v", got, err)
	}
	if len(keys.saved) != 1 || len(keys.saved[0]) != 2 {
		t.Fatalf("everything found is saved on the connection: %v", keys.saved)
	}
}

func TestAFailureToSaveStillGivesTheUserTheValues(t *testing.T) {
	logger, hook := logtest.NewNullLogger()
	calls := &fakeCalls{status: 200, body: `{"account":{"id":"1234"}}`}
	keys := &fakeKeys{saveErr: errors.New("database down")}
	k := boundSignIn(signInIntegration("token-exchange", accountSession()), keys, calls, true)
	k.log = logrus.NewEntry(logger)
	got, err := k.SessionValues(context.Background(), "acme", "one", nil)
	if err != nil || got["account_id"] != "1234" {
		t.Fatalf("the sign-in should carry on: %v %v", got, err)
	}
	entries := hook.AllEntries()
	if len(entries) != 1 || entries[0].Data["integration"] != "acme" || entries[0].Data["tenant"] != "one" {
		t.Fatalf("want one line naming integration and tenant: %+v", entries)
	}
}

func TestAnUnreadableConnectionFailsTheLookupClosed(t *testing.T) {
	calls := &fakeCalls{status: 200, body: `{"account":{"id":"1234"}}`}
	keys := &fakeKeys{readErr: errors.New("database down")}
	k := boundSignIn(signInIntegration("token-exchange", accountSession()), keys, calls, true)
	got, err := k.SessionValues(context.Background(), "acme", "one", nil)
	if err == nil || got != nil || len(calls.reqs) != 0 {
		t.Fatalf("want an error and no call: %v %v %d", got, err, len(calls.reqs))
	}
}

func TestALargeNumberInTheAnswerKeepsEveryDigit(t *testing.T) {
	calls := &fakeCalls{status: 200, body: `{"account":{"id":9007199254740993}}`}
	keys := &fakeKeys{}
	k := boundSignIn(signInIntegration("token-exchange", accountSession()), keys, calls, true)
	got, err := k.SessionValues(context.Background(), "acme", "one", nil)
	if err != nil || fmt.Sprint(got["account_id"]) != "9007199254740993" {
		t.Fatalf("got %v %v", got, err)
	}
}

func TestSessionValuesMakeNoCallWithoutALookupOrTheRightConnection(t *testing.T) {
	calls := &fakeCalls{status: 200, body: `{}`}
	for name, it := range map[string]spec.Integration{
		"no session": signInIntegration("token-exchange", nil),
		"static":     signInIntegration("static", accountSession()),
	} {
		k := boundSignIn(it, &fakeKeys{}, calls, true)
		if got, err := k.SessionValues(context.Background(), "acme", "one", nil); got != nil || err != nil {
			t.Errorf("%s: want nothing, got %v %v", name, got, err)
		}
	}
	if len(calls.reqs) != 0 {
		t.Fatalf("no call expected, got %+v", calls.reqs)
	}
}

func TestSessionValuesFailClosed(t *testing.T) {
	cases := map[string]*fakeCalls{
		"send fails": {err: errors.New("unreachable")},
		"refused":    {status: 403, body: `{"errors":"denied"}`},
		"not json":   {status: 200, body: `<html>`},
	}
	for name, calls := range cases {
		k := boundSignIn(signInIntegration("token-exchange", accountSession()), &fakeKeys{}, calls, true)
		got, err := k.SessionValues(context.Background(), "acme", "one", nil)
		if err == nil || got != nil {
			t.Errorf("%s: want an error and no values, got %v %v", name, got, err)
		}
	}
	k := boundSignIn(signInIntegration("token-exchange", accountSession()), &fakeKeys{}, &fakeCalls{}, false)
	if _, err := k.SessionValues(context.Background(), "acme", "one", nil); !errors.Is(err, errNotReady) {
		t.Errorf("a store that is not ready is reported: %v", err)
	}
}

func TestSessionValuesLeaveOutAPathTheAnswerLacks(t *testing.T) {
	calls := &fakeCalls{status: 200, body: `{"account":{}}`}
	k := boundSignIn(signInIntegration("token-exchange", accountSession()), &fakeKeys{}, calls, true)
	got, err := k.SessionValues(context.Background(), "acme", "one", nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("a missing path means no value: %v %v", got, err)
	}
}

func TestARefusedLookupLogsStatusButNoSecret(t *testing.T) {
	logger, hook := logtest.NewNullLogger()
	calls := &fakeCalls{status: 403, body: "secret-answer-body"}
	k := boundSignIn(signInIntegration("token-exchange", accountSession()), &fakeKeys{}, calls, true)
	k.log = logrus.NewEntry(logger)
	if _, err := k.SessionValues(context.Background(), "acme", "one", nil); err == nil {
		t.Fatal("want an error")
	}
	entries := hook.AllEntries()
	if len(entries) != 1 || entries[0].Data["status"] != 403 || entries[0].Data["integration"] != "acme" || entries[0].Data["tenant"] != "one" {
		t.Fatalf("want one line with integration, tenant and status, got %+v", entries)
	}
	for _, e := range entries {
		line, _ := e.String()
		if strings.Contains(line, "secret-answer-body") || strings.Contains(line, subjectSecret) {
			t.Fatalf("a log line carries a secret: %s", line)
		}
	}
}

func TestBindReadsTheServiceStateOnEveryCall(t *testing.T) {
	it := signInIntegration("token-exchange", accountSession())
	s := New(Deps{Manifest: manifestOf(it)})
	k := NewSignIn()
	k.Bind(s)
	if err := k.ObtainOnSignIn(context.Background(), "acme", "one", "tok"); !errors.Is(err, errNotReady) {
		t.Fatalf("a service that is not ready should report it: %v", err)
	}
	if _, err := k.SessionValues(context.Background(), "acme", "one", nil); !errors.Is(err, errNotReady) {
		t.Fatalf("a service that is not ready should report it: %v", err)
	}
	s.mu.Lock()
	s.manager = connections.NewManager(nil, nil, s.Set, nil)
	s.pacer = pacing.NewClient(s.manager, s.Set, nil)
	s.mu.Unlock()
	keys, call, ok := k.src.Load().ready()
	if !ok || keys == nil || call == nil {
		t.Fatal("a ready service should supply its manager and client")
	}
}

func TestSessionValuesCanReadTheTailOfAGlobalId(t *testing.T) {
	session := &spec.Session{
		Request: spec.RequestSpec{Path: "/account"},
		Claims:  map[string]string{"app_metadata.account_id": "account.id|tail"},
	}
	calls := &fakeCalls{status: 200, body: `{"account":{"id":"gid://acme/Account/1234"}}`}
	k := boundSignIn(signInIntegration("token-exchange", session), &fakeKeys{}, calls, true)
	got, err := k.SessionValues(context.Background(), "acme", "one", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got["account_id"] != "1234" || len(got) != 1 {
		t.Fatalf("want account_id 1234, got %v", got)
	}
}

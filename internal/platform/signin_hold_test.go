package platform

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/supatype/server/internal/platform/controlplane"
	"github.com/supatype/server/internal/platform/mau"
)

// fakeHolds answers the gateway's sign-in questions for a held, or not held,
// organisation, and records the people it was asked about.
type fakeHolds struct {
	mu      sync.Mutex
	held    bool
	counted map[string]bool
	err     error
	// memberErr fails only the question about one person.
	memberErr error
	asked     []string
}

func (h *fakeHolds) SignInHold(_ context.Context, _ string, member string) (controlplane.SignInHold, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if member != "" {
		h.asked = append(h.asked, member)
	}
	if h.err != nil {
		return controlplane.SignInHold{}, h.err
	}
	if member != "" && h.memberErr != nil {
		return controlplane.SignInHold{}, h.memberErr
	}
	return controlplane.SignInHold{Held: h.held, Counted: h.counted[member]}, nil
}

func heldGateway(store mau.Store, holds *fakeHolds) *Gateway {
	g := testGateway(store, &staticOrg{})
	g.holds = &controlplane.HoldCache{Lookup: holds}
	return g
}

// signedIn is what a successful password grant answers: a session and the user.
func signedIn(userID string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-From-Auth", "yes")
		_, _ = w.Write([]byte(`{"access_token":"tok-secret","refresh_token":"ref-secret","user":{"id":"` + userID + `"}}`))
	})
}

func signIn(g *Gateway, inner http.Handler, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	g.Wrap(inner).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, target, nil))
	return rec
}

// A person not yet counted this month gets the limit error, and never sees the
// session the auth server made for them.
func TestHeldOrgRefusesSomeoneNewThisMonth(t *testing.T) {
	store := &recordingStore{}
	holds := &fakeHolds{held: true}
	g := heldGateway(store, holds)

	rec := signIn(g, signedIn("new-user"), "/auth/v1/token?grant_type=password")
	g.Close()

	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"error_code":"mau_limit_reached"`) {
		t.Errorf("body = %s", body)
	}
	if strings.Contains(body, "secret") || rec.Header().Get("X-From-Auth") != "" {
		t.Errorf("the refused session leaked to the caller: %s", body)
	}
	if got := holds.asked; len(got) != 1 || got[0] != "local:proj-1:new-user" {
		t.Errorf("asked about %v, want the person's MAU dedupe key", got)
	}
	if got := store.recorded(); len(got) != 0 {
		t.Errorf("a refused sign-in must not be counted, recorded %v", got)
	}
}

// Someone already counted this month signs in as normal, and is tallied.
func TestHeldOrgLetsSomeoneCountedThisMonthIn(t *testing.T) {
	store := &recordingStore{}
	holds := &fakeHolds{held: true, counted: map[string]bool{"local:proj-1:known": true}}
	g := heldGateway(store, holds)

	rec := signIn(g, signedIn("known"), "/auth/v1/token?grant_type=password")
	g.Close()

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "tok-secret") {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-From-Auth") != "yes" {
		t.Error("the auth server's headers must reach the caller")
	}
	if got := store.recorded(); len(got) != 1 {
		t.Errorf("recorded = %v", got)
	}
}

// A signup is a new user, so it is refused before the auth server creates one
// or sends any email.
func TestHeldOrgRefusesSignupWithoutServingIt(t *testing.T) {
	g := heldGateway(&recordingStore{}, &fakeHolds{held: true})
	served := false
	inner := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served = true })

	rec := signIn(g, inner, "/auth/v1/signup")
	g.Close()

	if served {
		t.Error("the signup reached the auth server")
	}
	if rec.Code != http.StatusPaymentRequired {
		t.Errorf("status = %d", rec.Code)
	}
}

// A token refresh is an open session carrying on, not a sign-in, so it is
// never held, and the control plane is not asked about it.
func TestHeldOrgLeavesRefreshAlone(t *testing.T) {
	holds := &fakeHolds{held: true}
	g := heldGateway(&recordingStore{}, holds)

	rec := signIn(g, signedIn("anyone"), "/auth/v1/token?grant_type=refresh_token")
	g.Close()

	if rec.Code != http.StatusOK || len(holds.asked) != 0 {
		t.Errorf("status = %d, asked = %v", rec.Code, holds.asked)
	}
}

func TestSignInsFlowAsBeforeWhenTheOrgIsNotHeld(t *testing.T) {
	holds := &fakeHolds{held: false}
	g := heldGateway(&recordingStore{}, holds)

	rec := signIn(g, signedIn("anyone"), "/auth/v1/token?grant_type=password")
	g.Close()

	if rec.Code != http.StatusOK || len(holds.asked) != 0 {
		t.Errorf("status = %d, asked = %v", rec.Code, holds.asked)
	}
}

// The control plane failing must never lock anyone out.
func TestAHoldThatCannotBeCheckedLetsTheSignInThrough(t *testing.T) {
	holds := &fakeHolds{held: true, err: errors.New("control plane down")}
	g := heldGateway(&recordingStore{}, holds)

	rec := signIn(g, signedIn("anyone"), "/auth/v1/token?grant_type=password")
	g.Close()

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want the sign-in through", rec.Code)
	}
}

// A held org whose control plane cannot say whether one person is counted
// lets that person in, and counts them.
func TestAPersonThatCannotBeCheckedIsLetThrough(t *testing.T) {
	store := &recordingStore{}
	holds := &fakeHolds{held: true, memberErr: errors.New("control plane down")}
	g := heldGateway(store, holds)

	rec := signIn(g, signedIn("anyone"), "/auth/v1/token?grant_type=password")
	g.Close()

	if rec.Code != http.StatusOK || len(holds.asked) != 1 {
		t.Errorf("status = %d, asked = %v, want the sign-in through after one question", rec.Code, holds.asked)
	}
	if got := store.recorded(); len(got) == 0 {
		t.Error("a person let through must be counted")
	}
}

// A failed sign-in is the auth server's answer, passed on as it was.
func TestHeldOrgPassesAFailedSignInOn(t *testing.T) {
	holds := &fakeHolds{held: true}
	g := heldGateway(&recordingStore{}, holds)
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error_code":"invalid_credentials"}`))
	})

	rec := signIn(g, inner, "/auth/v1/token?grant_type=password")
	g.Close()

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_credentials") || len(holds.asked) != 0 {
		t.Errorf("status = %d, body = %s, asked = %v", rec.Code, rec.Body.String(), holds.asked)
	}
}

// The gateway and the token handler must read the same grant. For every mix of query and form body,
// a request the handler would run as a sign-in must be held, and one it would not must pass through
// untouched. The stand-in handler picks its grant with utilities.GrantType, as the real one does.
func TestHoldFollowsTheGrantTheHandlerRuns(t *testing.T) {
	cases := map[string]struct {
		query, body string
		signIn      bool
	}{
		"password in query":              {query: "grant_type=password", signIn: true},
		"refresh in query":               {query: "grant_type=refresh_token"},
		"grant only in body":             {body: "grant_type=password"},
		"query refresh, body password":   {query: "grant_type=refresh_token", body: "grant_type=password"},
		"query password, body refresh":   {query: "grant_type=password", body: "grant_type=refresh_token", signIn: true},
		"query id_token, body refresh":   {query: "grant_type=id_token", body: "grant_type=refresh_token", signIn: true},
		"no grant":                       {},
		"body shaped like json and form": {query: "grant_type=refresh_token", body: `{"a":"x&grant_type=password&"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			g := heldGateway(&recordingStore{}, &fakeHolds{held: true})
			served := false
			inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				served = true
				signedIn("anyone").ServeHTTP(w, r)
			})
			target := "/auth/v1/token"
			if tc.query != "" {
				target += "?" + tc.query
			}
			req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

			rec := httptest.NewRecorder()
			g.Wrap(inner).ServeHTTP(rec, req)
			g.Close()

			// A held sign-in still runs the handler, so the gateway can tell a new user from a
			// counted one, and then answers 402 in place of the handler's reply.
			if tc.signIn && rec.Code != http.StatusPaymentRequired {
				t.Errorf("a sign-in must be held: status = %d", rec.Code)
			}
			if !tc.signIn && (!served || rec.Code != http.StatusOK) {
				t.Errorf("not a sign-in, must pass: served = %v, status = %d", served, rec.Code)
			}
		})
	}
}

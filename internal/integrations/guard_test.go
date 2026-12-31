package integrations

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/proxy"
)

// loopbackService is a service whose only integration obtains its key by a token exchange at a
// loopback address, and the count of calls that address received.
func loopbackService(t *testing.T, allowPrivate bool) (*Service, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	m := &proxy.RouteManifest{}
	s := newTestService(t, Deps{Manifest: func() *proxy.RouteManifest { return m }, AllowPrivateAddresses: allowPrivate})
	s.built, s.builtFor = &spec.Set{Integrations: map[string]spec.Integration{
		"acme": {Name: "acme", Connection: &spec.Connection{
			Obtain: "token-exchange", KeyURL: srv.URL + "/token", Exchange: &spec.Form{Form: map[string]spec.Value{"t": {Literal: "{tenant}"}}},
		}},
	}}, m
	return s, &hits
}

func TestAKeyCallToALoopbackAddressIsRefusedByDefault(t *testing.T) {
	s, hits := loopbackService(t, false)
	err := s.buildManager(storeStub{}).ObtainOnSignIn(context.Background(), "acme", "t1", "subject")
	if !errors.Is(err, connections.ErrUnreachable) {
		t.Errorf("error = %v, want the outside service to be unreachable", err)
	}
	if hits.Load() != 0 {
		t.Errorf("the loopback service was called %d times with the guard on", hits.Load())
	}
}

func TestTheSettingLetsAKeyCallReachALoopbackAddress(t *testing.T) {
	s, hits := loopbackService(t, true)
	err := s.buildManager(storeStub{}).ObtainOnSignIn(context.Background(), "acme", "t1", "subject")
	var refused *connections.StatusError
	if !errors.As(err, &refused) || refused.Status != http.StatusBadRequest {
		t.Errorf("error = %v, want the service's own 400", err)
	}
	if hits.Load() != 1 {
		t.Errorf("the loopback service was called %d times with the guard off", hits.Load())
	}
}

func TestACallThroughThePacingClientDoesNotFollowARedirect(t *testing.T) {
	var hits atomic.Int32
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("X-Integration-Key") != "" {
			leaked.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()

	s := newTestService(t, Deps{AllowPrivateAddresses: true})
	req, err := http.NewRequest(http.MethodGet, origin.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Integration-Key", "held-key")
	resp, err := s.guardedClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusFound {
		t.Errorf("status = %d, want the redirect itself", resp.StatusCode)
	}
	if hits.Load() != 0 || leaked.Load() {
		t.Errorf("redirect target was called %d times, header seen: %v", hits.Load(), leaked.Load())
	}
}

func TestACallThroughThePacingClientIsGuardedToo(t *testing.T) {
	for _, allow := range []bool{false, true} {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
		s := newTestService(t, Deps{AllowPrivateAddresses: allow})
		resp, err := s.guardedClient().Get(srv.URL)
		if resp != nil {
			_ = resp.Body.Close()
		}
		srv.Close()
		if allow && (err != nil || hits.Load() != 1) {
			t.Errorf("guard off: err = %v, hits = %d", err, hits.Load())
		}
		if !allow && (err == nil || hits.Load() != 0) {
			t.Errorf("guard on: err = %v, hits = %d", err, hits.Load())
		}
	}
}

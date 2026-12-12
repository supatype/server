package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
)

// errNotReady is what a sign-in hook answers when the integration needs the stored keys and the
// feature is not up (no database, schema missing). The sign-in logs it and carries on.
var errNotReady = errors.New("integrations: the connection store is not ready")

// keyStore is the part of the connection manager a sign-in uses.
type keyStore interface {
	Current(ctx context.Context, integration, tenant string) (connections.Key, error)
	ObtainOnSignIn(ctx context.Context, integration, tenant, subjectToken string) error
}

// callFunc sends a request to the outside service with the tenant's key (pacing.Client.Do).
type callFunc func(ctx context.Context, integration, tenant string, req spec.RequestSpec, vars map[string]string) (*pacing.Response, error)

// signInSource is what the sign-in hook reads: the live definitions, and the stored keys and the
// client once the service is ready.
type signInSource struct {
	set     func() *spec.Set
	secrets spec.Secrets
	ready   func() (keyStore, callFunc, bool)
}

// SignIn is the integrations hook of a token exchange sign-in. The auth service takes it through a
// small interface of its own, so it is built first and bound to the service once that exists.
type SignIn struct {
	src atomic.Pointer[signInSource]
	log *logrus.Entry
}

// NewSignIn builds an unbound hook. Until Bind it does nothing.
func NewSignIn() *SignIn {
	return &SignIn{log: logrus.WithField("component", "integrations")}
}

// Bind connects the hook to the service. The service's state is read on every call, so a service
// that becomes ready later is picked up.
func (k *SignIn) Bind(s *Service) {
	k.src.Store(&signInSource{set: s.Set, secrets: s.deps.Secrets, ready: func() (keyStore, callFunc, bool) {
		s.mu.Lock()
		manager, pacer := s.manager, s.pacer
		s.mu.Unlock()
		if manager == nil || pacer == nil {
			return nil, nil, false
		}
		return manager, pacer.Do, true
	}})
}

// connection returns the integration's connection when the integration declares a sign-in and
// obtains its keys by token exchange. The trusted issuer is matched to it by name.
func (src *signInSource) connection(integration string) (spec.Connection, bool) {
	it, ok := src.set().Integration(integration)
	if !ok || it.SignIn == nil || it.Connection == nil || it.Connection.Obtain != "token-exchange" {
		return spec.Connection{}, false
	}
	return *it.Connection, true
}

// ObtainOnSignIn fetches and stores the tenant's key unless the tenant holds a usable one. A
// connection that needs the owner again or was removed is obtained afresh. An integration that does
// not obtain keys by token exchange is left alone with no call.
func (k *SignIn) ObtainOnSignIn(ctx context.Context, integration, tenant, subjectToken string) error {
	src := k.src.Load()
	if src == nil {
		return nil
	}
	if _, ok := src.connection(integration); !ok {
		return nil
	}
	keys, _, ok := src.ready()
	if !ok {
		return errNotReady
	}
	_, err := keys.Current(ctx, integration, tenant)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, connections.ErrNoConnection), errors.Is(err, connections.ErrNeedsReauth), errors.Is(err, connections.ErrRemoved):
		return keys.ObtainOnSignIn(ctx, integration, tenant, subjectToken)
	}
	return err
}

// SessionValues makes the connection's session lookup for the claims appMetadata lacks and returns
// the values found, keyed by their app_metadata name. It makes no call when the connection has no
// session lookup or every named claim is already held.
func (k *SignIn) SessionValues(ctx context.Context, integration, tenant string, appMetadata map[string]any) (map[string]any, error) {
	src := k.src.Load()
	if src == nil {
		return nil, nil
	}
	conn, ok := src.connection(integration)
	if !ok || conn.Session == nil {
		return nil, nil
	}
	missing := missingClaims(conn.Session.Claims, appMetadata)
	if len(missing) == 0 {
		return nil, nil
	}
	_, call, ok := src.ready()
	if !ok {
		return nil, errNotReady
	}
	req := conn.Session.Request
	if req.Method == "" {
		req.Method = http.MethodGet
	}
	resp, err := call(ctx, integration, tenant, req, nil)
	if err != nil {
		return nil, err
	}
	if resp.Status < 200 || resp.Status > 299 {
		k.log.WithFields(logrus.Fields{"integration": integration, "tenant": tenant, "status": resp.Status}).
			Warn("the session lookup was refused")
		return nil, fmt.Errorf("integration %s: the session lookup answered %d", integration, resp.Status)
	}
	var decoded any
	if err := json.Unmarshal(resp.Body, &decoded); err != nil {
		return nil, fmt.Errorf("integration %s: the session lookup answer is not JSON", integration)
	}
	return pickClaims(missing, decoded), nil
}

// missingClaims maps each named app_metadata field the user does not hold yet to the path in the
// lookup answer that carries it.
func missingClaims(claims map[string]string, appMetadata map[string]any) map[string]string {
	missing := map[string]string{}
	for claim, path := range claims {
		name := strings.TrimPrefix(claim, spec.SessionClaimPrefix)
		if _, held := appMetadata[name]; !held {
			missing[name] = path
		}
	}
	return missing
}

// pickClaims reads each path from the answer. A path the answer does not have is left out, so the
// user simply lacks that value.
func pickClaims(paths map[string]string, answer any) map[string]any {
	out := map[string]any{}
	for name, path := range paths {
		if v, ok := spec.Get(answer, path); ok && v != nil {
			out[name] = v
		}
	}
	return out
}

package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/supatype/server/internal/cimd"
	"github.com/supatype/server/internal/integrations/connections"
	eventsync "github.com/supatype/server/internal/integrations/sync"
	"github.com/supatype/server/internal/utilities"
)

// pastedRoutes are the routes of connections whose key a person pastes, on the open store.
func (s *Service) pastedRoutes() *connections.PastedRoutes {
	s.mu.Lock()
	manager, st := s.manager, s.store
	s.mu.Unlock()
	if manager == nil || st == nil {
		return nil
	}
	return &connections.PastedRoutes{
		Keys:       connections.NewPastedKeys(manager, s.callSetup),
		CatchUps:   promptCatchUps{CatchUpStore: st, wake: s.wakeSync},
		ServiceKey: s.serviceKey,
		EventsURL:  s.eventsURL,
		Actor:      s.deps.Actor,

		NonProduction: s.deps.NonProduction,
	}
}

// pasted serves one of the pasted connection routes once the feature is ready.
func (s *Service) pasted(serve func(*connections.PastedRoutes) http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.admit(w) {
			return
		}
		routes := s.pastedRoutes()
		if routes == nil {
			utilities.WriteCodeMessage(w, http.StatusServiceUnavailable, "integrations_unavailable", "integrations are not available on this server")
			return
		}
		serve(routes)(w, r)
	}
}

// callSetup runs a setup hook. What it says no with is for a person to read.
func (s *Service) callSetup(ctx context.Context, hook string, payload []byte) (json.RawMessage, error) {
	if s.deps.LongHooks == nil {
		return nil, connections.ErrSetupUnavailable
	}
	answer, err := s.deps.LongHooks.Call(ctx, hook, payload)
	var no *eventsync.HookRefusal
	if errors.As(err, &no) {
		return nil, &connections.SetupRefusal{Message: no.Message}
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", connections.ErrSetupUnavailable, err)
	}
	return answer.Rows, nil
}

// eventsURL is where an outside service sends an integration's events, and whether it could: the
// address has to be https on a public name or address.
func (s *Service) eventsURL(integration string) (string, bool) {
	base := strings.TrimRight(s.deps.PublicURL, "/")
	address := base + "/events/v1/" + url.PathEscape(integration)
	parsed, err := url.Parse(base)
	if err != nil {
		return address, false
	}
	return address, parsed.Scheme == "https" && isPublicHost(parsed.Hostname())
}

// localNames are the endings no public DNS answers for.
var localNames = []string{".localhost", ".local", ".internal", ".test", ".home.arpa"}

func isPublicHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return cimd.PublicIP(ip)
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, end := range localNames {
		if strings.HasSuffix(host, end) {
			return false
		}
	}
	return strings.Contains(host, ".")
}

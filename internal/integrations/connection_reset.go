package integrations

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/supatype/server/internal/utilities"
)

type resetConnectionRequest struct {
	Tenant string `json:"tenant"`
}

// resetConnection serves POST /integrations/v1/connections/{integration}/reset. It requires the
// service role key, marks the tenant's connection removed, and clears the sealed key so the next
// token-exchange sign-in acquires a fresh key for the integration's current credentials.
func (s *Service) resetConnection(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	reset := s.resetConn
	s.mu.Unlock()
	if !s.serviceRoleWhenReady(w, r, reset != nil) {
		return
	}

	integration := r.PathValue("integration")
	it, ok := s.Set().Integration(integration)
	if !ok || it.Connection == nil {
		utilities.WriteCodeMessage(w, http.StatusNotFound, "integration_not_found", "this integration is not configured")
		return
	}

	var req resetConnectionRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		utilities.WriteCodeMessage(w, http.StatusBadRequest, "invalid_request", "the body must be JSON with a tenant")
		return
	}
	tenant := strings.TrimSpace(req.Tenant)
	if tenant == "" {
		utilities.WriteCodeMessage(w, http.StatusBadRequest, "invalid_request", "tenant is required")
		return
	}
	pattern, err := it.TenantMatcher()
	if err != nil || (pattern != nil && !pattern.MatchString(tenant)) {
		utilities.WriteCodeMessage(w, http.StatusBadRequest, "bad_tenant", "tenant does not match the integration's tenantPattern")
		return
	}

	changed, err := reset(r.Context(), integration, tenant)
	if err != nil {
		s.log.WithError(err).WithFields(map[string]any{"integration": integration, "tenant": tenant}).Error("resetting connection failed")
		utilities.WriteCodeMessage(w, http.StatusInternalServerError, "internal_error", "could not reset the connection")
		return
	}
	if !changed {
		utilities.WriteCodeMessage(w, http.StatusNotFound, "no_connection", "no connection exists for this tenant")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"reset": true})
}

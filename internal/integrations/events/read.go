package events

import (
	"net/http"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// refusal is a delivery turned away with an error body.
type refusal struct {
	status  int
	code    string
	message string
}

// read picks the delivery id, topic and tenant out of a verified delivery. It stores nothing.
func (h *handler) read(r *http.Request, it spec.Integration, ev *spec.Events, body any) (*store.NewEvent, *refusal) {
	id := locate(ev.ID, r.Header, body)
	if !checkID(id) {
		return nil, &refusal{http.StatusBadRequest, "missing_event_id", "the delivery id is missing or too long"}
	}
	topic := locate(ev.Topic, r.Header, body)
	if topic == "" {
		return nil, &refusal{http.StatusBadRequest, "missing_topic", "the topic is missing"}
	}
	tenant, bad := h.tenant(r, it, ev, body)
	if bad != nil {
		return nil, bad
	}
	return &store.NewEvent{Integration: it.Name, EventID: id, Topic: topic, Tenant: tenant}, nil
}

// tenant reads the tenant, checks it against the integration's pattern and, when it came from a
// header, which the signature does not cover, against the stored connections.
func (h *handler) tenant(r *http.Request, it spec.Integration, ev *spec.Events, body any) (string, *refusal) {
	if ev.Tenant == nil {
		return "", nil
	}
	tenant := locate(*ev.Tenant, r.Header, body)
	if tenant == "" {
		return "", &refusal{http.StatusBadRequest, "missing_tenant", "the tenant is missing"}
	}
	re, err := tenantMatcher(it.TenantPattern)
	if err != nil {
		h.log.WithError(err).WithField("integration", it.Name).Error("tenantPattern does not compile")
		return "", &refusal{http.StatusServiceUnavailable, "integrations_unavailable", "the tenant pattern is not usable"}
	}
	if re != nil && !re.MatchString(tenant) {
		return "", &refusal{http.StatusBadRequest, "bad_tenant", "the tenant does not match the allowed form"}
	}
	// A header is never covered by the signature, whatever the definition says, so a tenant from
	// one always needs a stored connection.
	if ev.Tenant.Header == "" {
		return tenant, nil
	}
	return tenant, h.requireConnection(r, it.Name, tenant)
}

// requireConnection is the rule for a tenant taken from a header: it is accepted only for a tenant
// that already has a stored connection for this integration.
func (h *handler) requireConnection(r *http.Request, integration, tenant string) *refusal {
	has, err := h.connected.Has(r.Context(), integration, tenant)
	if err != nil {
		h.log.WithError(err).WithField("integration", integration).Error("connection check failed")
		return &refusal{http.StatusServiceUnavailable, "integrations_unavailable", "the connection check failed, try again"}
	}
	if !has {
		return &refusal{http.StatusBadRequest, "unknown_tenant", "no connection is stored for this tenant"}
	}
	return nil
}

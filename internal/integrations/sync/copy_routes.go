package sync

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/utilities"
)

// maxCopyBytes bounds the body of a first copy route: an integration name and a tenant.
const maxCopyBytes = 64 << 10

// CopyScheduler makes a tenant's first copy due. *Runner is the real one.
type CopyScheduler interface {
	ScheduleFirstCopy(ctx context.Context, integration, tenant string) (int, error)
}

// CopyRetrier puts failed first copies back to due. *store.Store is the real one.
type CopyRetrier interface {
	RetryFailedCopies(ctx context.Context, integration, tenant string) (int64, error)
}

type copyRequest struct {
	Integration string `json:"integration"`
	Tenant      string `json:"tenant"`
}

// requireServiceRole writes the 401 and returns false when the request is not the service role's.
func requireServiceRole(w http.ResponseWriter, req *http.Request, serviceKey func() string) bool {
	key := ""
	if serviceKey != nil {
		key = serviceKey()
	}
	if modes.ServiceRoleBearer(req, key) {
		return true
	}
	utilities.WriteCodeMessage(w, http.StatusUnauthorized, "service_role_required", "this route needs the service role key")
	return false
}

// readCopyRequest decodes a first copy route's body. It writes the 400 and returns false when the
// body is not JSON with an integration name.
func readCopyRequest(w http.ResponseWriter, req *http.Request) (copyRequest, bool) {
	var body copyRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxCopyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.Integration == "" {
		utilities.WriteCodeMessage(w, http.StatusBadRequest, "invalid_request", `the body must be JSON with an "integration" and a "tenant"`)
		return copyRequest{}, false
	}
	return body, true
}

// knownIntegration finds the named integration or writes the 404.
func knownIntegration(w http.ResponseWriter, set func() *spec.Set, name string) (spec.Integration, bool) {
	it, ok := set().Integration(name)
	if !ok {
		utilities.WriteCodeMessage(w, http.StatusNotFound, "integration_not_found", "no such integration")
	}
	return it, ok
}

// FirstCopyHandler serves POST /integrations/v1/first-copy for the service role. It starts a
// tenant's first copy for an integration whose key is static, which has no sign-in to start it. The
// body is {"integration": name, "tenant": value}. An unknown integration is a 404, one that is not
// static-key a 400. The answer is {"scheduled": n}, the number of models whose copy is now due.
func FirstCopyHandler(c CopyScheduler, set func() *spec.Set, serviceKey func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !requireServiceRole(w, req, serviceKey) {
			return
		}
		body, ok := readCopyRequest(w, req)
		if !ok || !copyTargetOK(w, set, body) {
			return
		}
		n, err := c.ScheduleFirstCopy(req.Context(), body.Integration, body.Tenant)
		if err != nil {
			logrus.WithFields(logrus.Fields{"component": "integrations.sync", "integration": body.Integration}).Error("first copy could not be scheduled")
			utilities.WriteCodeMessage(w, http.StatusInternalServerError, "first_copy_failed", "the first copy could not be scheduled")
			return
		}
		utilities.WriteJSONNoStore(w, http.StatusOK, map[string]int{"scheduled": n})
	})
}

// copyTargetOK checks the integration exists, keeps its key static, and the tenant is one it allows.
func copyTargetOK(w http.ResponseWriter, set func() *spec.Set, body copyRequest) bool {
	it, ok := knownIntegration(w, set, body.Integration)
	if !ok {
		return false
	}
	if it.Connection == nil || it.Connection.Obtain != "static" {
		utilities.WriteCodeMessage(w, http.StatusBadRequest, "not_static_key", "only an integration with a static key starts its first copy this way; the others start at sign-in")
		return false
	}
	re, err := it.TenantMatcher()
	if body.Tenant == "" || err != nil || (re != nil && !re.MatchString(body.Tenant)) {
		utilities.WriteCodeMessage(w, http.StatusBadRequest, "invalid_tenant", "the tenant is missing or does not match the integration's tenantPattern")
		return false
	}
	return true
}

// RetryCopiesHandler serves POST /integrations/v1/first-copy/retry for the service role. It puts the
// failed first copies of an integration back to due with their attempts reset, for one tenant when
// the body names it, else for every tenant. The body is {"integration": name, "tenant"?: value}. An
// unknown integration is a 404. The answer is {"retried": n}.
func RetryCopiesHandler(r CopyRetrier, set func() *spec.Set, serviceKey func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !requireServiceRole(w, req, serviceKey) {
			return
		}
		body, ok := readCopyRequest(w, req)
		if !ok {
			return
		}
		if _, ok := knownIntegration(w, set, body.Integration); !ok {
			return
		}
		n, err := r.RetryFailedCopies(req.Context(), body.Integration, body.Tenant)
		if err != nil {
			logrus.WithFields(logrus.Fields{"component": "integrations.sync", "integration": body.Integration}).Error("failed copies could not be retried")
			utilities.WriteCodeMessage(w, http.StatusInternalServerError, "retry_failed", "the failed copies could not be retried")
			return
		}
		utilities.WriteJSONNoStore(w, http.StatusOK, map[string]int64{"retried": n})
	})
}

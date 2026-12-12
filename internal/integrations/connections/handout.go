package connections

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/modes"
)

const (
	// renewWindow is how close to expiry a key is renewed before it is handed out.
	renewWindow = 60 * time.Second
	// maxHandoutBody bounds the request body: it holds one tenant name.
	maxHandoutBody = 4 << 10
)

// BudgetReading is the last budget reading for a tenant, as the hand-out reports it.
type BudgetReading struct {
	Remaining float64
	UpdatedAt time.Time
}

// BudgetReader returns the last budget reading for an integration and tenant. The pacing package
// keeps it; it is passed in as a function because pacing imports this package.
type BudgetReader func(integration, tenant string) (BudgetReading, bool)

// Renewer renews the stored key of a tenant under the row lock. It is the seam to the renewal code:
// a nil Renewer hands a key out as stored.
type Renewer func(ctx context.Context, integration, tenant string) error

// HandoutOption adds an optional part to the hand-out handler.
type HandoutOption func(*handout)

// WithBudget makes the response carry the tenant's last budget reading.
func WithBudget(r BudgetReader) HandoutOption { return func(h *handout) { h.budget = r } }

// WithRenewer makes the handler renew a key that is within a minute of its expiry before it is
// returned.
func WithRenewer(r Renewer) HandoutOption { return func(h *handout) { h.renew = r } }

type handout struct {
	m          *Manager
	serviceKey func() string
	budget     BudgetReader
	renew      Renewer
	log        *logrus.Entry
}

// HandoutHandler serves POST /integrations/v1/connections/{integration}/key (contract 4.3). It
// answers only the service role, and the key appears nowhere but the body of a 200. The route
// pattern must carry the {integration} path value.
func HandoutHandler(m *Manager, serviceKey func() string, opts ...HandoutOption) http.Handler {
	h := &handout{m: m, serviceKey: serviceKey, log: logrus.WithField("component", "integrations")}
	for _, o := range opts {
		o(h)
	}
	return h
}

type handoutRequest struct {
	Tenant string `json:"tenant"`
}

type handoutHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type handoutBudget struct {
	Remaining float64 `json:"remaining"`
	UpdatedAt string  `json:"updatedAt"`
}

type handoutResponse struct {
	Key       string         `json:"key"`
	ExpiresAt *string        `json:"expiresAt"`
	BaseURL   string         `json:"baseUrl"`
	Header    handoutHeader  `json:"header"`
	Budget    *handoutBudget `json:"budget"`
}

func (h *handout) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	integration := r.PathValue("integration")
	status, tenant := h.serve(w, r, integration)
	entry := h.log.WithFields(logrus.Fields{"integration": integration, "tenant": tenant, "status": status})
	if status >= http.StatusInternalServerError {
		entry.Error("key hand-out failed")
		return
	}
	entry.Debug("key hand-out")
}

// serve answers the request and returns the status it wrote and the tenant it read.
func (h *handout) serve(w http.ResponseWriter, r *http.Request, integration string) (int, string) {
	if !modes.ServiceRoleBearer(r, h.serviceKey()) {
		return writeHandoutError(w, http.StatusUnauthorized, "service_role_required", "this route needs the service role key"), ""
	}
	req, ok := readHandoutRequest(w, r)
	if !ok {
		return http.StatusBadRequest, ""
	}
	conn, err := h.m.connectionSpec(integration)
	if err != nil {
		return writeKeyError(w, err), req.Tenant
	}
	if !tenantAllowed(h.m.set(), integration, req.Tenant) {
		return writeHandoutError(w, http.StatusBadRequest, "bad_tenant", "tenant does not match the integration's tenant pattern"), req.Tenant
	}
	key, err := h.currentKey(r.Context(), integration, req.Tenant)
	if err != nil {
		return writeKeyError(w, err), req.Tenant
	}
	return h.writeKey(w, integration, req.Tenant, conn, key), req.Tenant
}

// currentKey reads the key, renewing it first when it is about to expire.
func (h *handout) currentKey(ctx context.Context, integration, tenant string) (Key, error) {
	key, err := h.m.Current(ctx, integration, tenant)
	if err != nil || h.renew == nil || key.ExpiresAt == nil || time.Until(*key.ExpiresAt) >= renewWindow {
		return key, err
	}
	if err := h.renew(ctx, integration, tenant); err != nil {
		return Key{}, &renewalError{cause: err}
	}
	return h.m.Current(ctx, integration, tenant)
}

// renewalError marks a failed renewal. Its text is never sent to the caller: it may name the
// outside service's reply.
type renewalError struct{ cause error }

func (e *renewalError) Error() string { return "connections: renewal failed" }
func (e *renewalError) Unwrap() error { return e.cause }

func readHandoutRequest(w http.ResponseWriter, r *http.Request) (handoutRequest, bool) {
	var req handoutRequest
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxHandoutBody)).Decode(&req)
	if err != nil && !errors.Is(err, io.EOF) {
		writeHandoutError(w, http.StatusBadRequest, "invalid_request", "the body must be JSON like {\"tenant\": \"...\"}")
		return req, false
	}
	return req, true
}

// tenantAllowed checks the tenant against the definition's pattern, anchored. With no pattern any
// tenant is allowed.
func tenantAllowed(set *spec.Set, integration, tenant string) bool {
	it, ok := set.Integration(integration)
	if !ok || it.TenantPattern == "" {
		return true
	}
	re, err := regexp.Compile(`^(?:` + it.TenantPattern + `)$`)
	return err == nil && re.MatchString(tenant)
}

func (h *handout) writeKey(w http.ResponseWriter, integration, tenant string, conn spec.Connection, key Key) int {
	base, err := spec.Expand(conn.BaseURL, map[string]string{spec.VarTenant: tenant})
	if err != nil {
		return writeHandoutError(w, http.StatusInternalServerError, "internal_error", "the connection's base URL cannot be built")
	}
	name, value, err := applyHeader(conn.Apply, key.Value)
	if err != nil {
		return writeHandoutError(w, http.StatusInternalServerError, "internal_error", "the connection's key header cannot be built")
	}
	out := handoutResponse{Key: key.Value, BaseURL: base, Header: handoutHeader{Name: name, Value: value}}
	if key.ExpiresAt != nil {
		s := key.ExpiresAt.UTC().Format(time.RFC3339)
		out.ExpiresAt = &s
	}
	if h.budget != nil {
		if b, ok := h.budget(integration, tenant); ok {
			out.Budget = &handoutBudget{Remaining: b.Remaining, UpdatedAt: b.UpdatedAt.UTC().Format(time.RFC3339)}
		}
	}
	return writeHandoutJSON(w, http.StatusOK, out)
}

func applyHeader(ap spec.Apply, key string) (string, string, error) {
	name, format := ap.Header, ap.Format
	if name == "" {
		name = "Authorization"
	}
	if format == "" {
		format = "Bearer {key}"
	}
	value, err := spec.Expand(format, map[string]string{spec.VarKey: key})
	return name, value, err
}

// writeKeyError maps what the manager returns to the codes of contract 4.3. Nothing of the error's
// text is sent: only a fixed message per code.
func writeKeyError(w http.ResponseWriter, err error) int {
	var renewal *renewalError
	switch {
	case errors.Is(err, ErrNoConnection), errors.Is(err, ErrNotConfigured):
		return writeHandoutError(w, http.StatusNotFound, "no_connection", "no connection for this integration and tenant")
	case errors.Is(err, ErrNeedsReauth):
		return writeHandoutError(w, http.StatusConflict, "needs_reauth", "the owner must connect again")
	case errors.Is(err, ErrRemoved):
		return writeHandoutError(w, http.StatusGone, "removed", "the connection was removed")
	case errors.Is(err, ErrEncryptionKeyMissing):
		return writeHandoutError(w, http.StatusServiceUnavailable, "encryption_key_missing", "the encryption key for this connection is not available")
	case errors.Is(err, spec.ErrSecretMissing):
		return writeHandoutError(w, http.StatusServiceUnavailable, "secret_missing", "a secret this integration needs is not set")
	case errors.As(err, &renewal):
		return writeHandoutError(w, http.StatusServiceUnavailable, "renewal_failed", "the key could not be renewed")
	}
	return writeHandoutError(w, http.StatusInternalServerError, "internal_error", "the key could not be read")
}

func writeHandoutError(w http.ResponseWriter, status int, code, message string) int {
	return writeHandoutJSON(w, status, map[string]string{"code": code, "message": message})
}

func writeHandoutJSON(w http.ResponseWriter, status int, body any) int {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
	return status
}

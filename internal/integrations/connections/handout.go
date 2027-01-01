package connections

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/utilities"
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

// handoutRequest names the connection by its tenant, or by a session value one connection holds. At
// most one of the two is sent; neither means the tenant is empty, as for a platform with no tenants.
type handoutRequest struct {
	Tenant *string                    `json:"tenant"`
	Match  map[string]json.RawMessage `json:"match"`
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
	// Tenant is the tenant the key belongs to: the one asked for, or the one a match resolved to.
	Tenant string `json:"tenant"`
	// SiteAddress is the project's own site, when a person gave it beside the key.
	SiteAddress string `json:"siteAddress,omitempty"`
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
		return writeKeyError(w, err), req.tenantAsked()
	}
	tenant, status := h.resolveTenant(r.Context(), w, integration, req)
	if status != 0 {
		return status, tenant
	}
	key, err := h.currentKey(r.Context(), integration, tenant)
	if err != nil {
		return writeKeyError(w, err), tenant
	}
	return h.writeKey(w, integration, tenant, conn, key), tenant
}

// resolveTenant settles which tenant the request is for. A request that cannot be answered has been
// written already and its status is returned; a zero status means go on with the tenant.
func (h *handout) resolveTenant(ctx context.Context, w http.ResponseWriter, integration string, req handoutRequest) (string, int) {
	if name, value, ok := req.matchPair(); ok {
		tenant, err := h.m.TenantHolding(ctx, integration, name, value)
		if err != nil {
			return "", writeKeyError(w, err)
		}
		return tenant, 0
	}
	tenant := req.tenantAsked()
	if !tenantAllowed(h.m.set(), integration, tenant) {
		return tenant, writeHandoutError(w, http.StatusBadRequest, "bad_tenant", "tenant does not match the integration's tenant pattern")
	}
	return tenant, 0
}

// currentKey reads the key, renewing it first when it is about to expire.
func (h *handout) currentKey(ctx context.Context, integration, tenant string) (Key, error) {
	key, err := h.m.Current(ctx, integration, tenant)
	if err != nil || h.renew == nil || key.ExpiresAt == nil || time.Until(*key.ExpiresAt) >= renewWindow {
		return key, err
	}
	if err := h.renew(ctx, integration, tenant); err != nil {
		if errors.Is(err, ErrNeedsReauth) {
			return Key{}, ErrNeedsReauth
		}
		// Any other failure is a failed renewal. Its text is dropped: it may name the outside
		// service's reply, and the caller is only ever told the fixed message for the code.
		return Key{}, ErrRenewalFailed
	}
	return h.m.Current(ctx, integration, tenant)
}

const handoutBodyHelp = "the body must be JSON like {\"tenant\": \"...\"} or {\"match\": {\"name\": \"value\"}}, not both"

func readHandoutRequest(w http.ResponseWriter, r *http.Request) (handoutRequest, bool) {
	var req handoutRequest
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxHandoutBody)).Decode(&req)
	if (err != nil && !errors.Is(err, io.EOF)) || !req.valid() {
		writeHandoutError(w, http.StatusBadRequest, "invalid_request", handoutBodyHelp)
		return req, false
	}
	return req, true
}

// tenantAsked is the tenant a request names, empty when it names none.
func (q handoutRequest) tenantAsked() string {
	if q.Tenant == nil {
		return ""
	}
	return *q.Tenant
}

// valid is true when the request names a tenant or one match, and not both. A match is one value
// name and a non-empty string or number.
func (q handoutRequest) valid() bool {
	if q.Match == nil {
		return true
	}
	_, _, ok := q.matchPair()
	return ok && q.Tenant == nil
}

// matchPair is the one name and value of a match, the value as text. A number keeps its own text, so
// 42 and "42" are the same value. Anything else is not a pair.
func (q handoutRequest) matchPair() (name, value string, ok bool) {
	if len(q.Match) != 1 {
		return "", "", false
	}
	var raw json.RawMessage
	for name, raw = range q.Match {
		break // the one entry
	}
	value, ok = matchText(raw)
	return name, value, ok && name != ""
}

// matchText reads a match value: a non-empty JSON string, or a JSON number as written.
func matchText(raw json.RawMessage) (string, bool) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, text != ""
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil && number != "" {
		return number.String(), true
	}
	return "", false
}

// tenantAllowed checks the tenant against the definition's pattern, anchored. With no pattern any
// tenant is allowed.
func tenantAllowed(set *spec.Set, integration, tenant string) bool {
	it, ok := set.Integration(integration)
	if !ok {
		return true
	}
	re, err := it.TenantMatcher()
	if err != nil {
		return false
	}
	return re == nil || re.MatchString(tenant)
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
	out := handoutResponse{Key: key.Value, BaseURL: base, Header: handoutHeader{Name: name, Value: value}, Tenant: tenant, SiteAddress: key.SiteAddress}
	if key.ExpiresAt != nil {
		s := key.ExpiresAt.UTC().Format(time.RFC3339)
		out.ExpiresAt = &s
	}
	if h.budget != nil {
		if b, ok := h.budget(integration, tenant); ok {
			out.Budget = &handoutBudget{Remaining: b.Remaining, UpdatedAt: b.UpdatedAt.UTC().Format(time.RFC3339)}
		}
	}
	utilities.WriteJSONNoStore(w, http.StatusOK, out)
	return http.StatusOK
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
	switch {
	case errors.Is(err, ErrNoConnection), errors.Is(err, ErrNotConfigured):
		return writeHandoutError(w, http.StatusNotFound, "no_connection", "no connection for this integration and tenant")
	case errors.Is(err, ErrAmbiguousMatch):
		return writeHandoutError(w, http.StatusConflict, "ambiguous_match", "more than one connection holds this value")
	case errors.Is(err, ErrNeedsReauth):
		return writeHandoutError(w, http.StatusConflict, "needs_reauth", "the owner must connect again")
	case errors.Is(err, ErrRemoved):
		return writeHandoutError(w, http.StatusGone, "removed", "the connection was removed")
	case errors.Is(err, ErrEncryptionKeyMissing):
		return writeHandoutError(w, http.StatusServiceUnavailable, "encryption_key_missing", "the encryption key for this connection is not available")
	case errors.Is(err, spec.ErrSecretMissing):
		return writeHandoutError(w, http.StatusServiceUnavailable, "secret_missing", "a secret this integration needs is not set")
	case errors.Is(err, ErrRenewalFailed):
		return writeHandoutError(w, http.StatusServiceUnavailable, "renewal_failed", "the key could not be renewed")
	}
	return writeHandoutError(w, http.StatusInternalServerError, "internal_error", "the key could not be read")
}

// writeHandoutError answers in the {"code", "message"} shape and returns the status it wrote, which
// the caller logs.
func writeHandoutError(w http.ResponseWriter, status int, code, message string) int {
	utilities.WriteCodeMessage(w, status, code, message)
	return status
}

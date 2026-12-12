package erasure

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/modes"
)

// maxRequestBytes bounds a request body: it holds two short strings.
const maxRequestBytes = 64 << 10

type subjectRequest struct {
	Tenant  string `json:"tenant"`
	Subject string `json:"subject"`
}

type tenantRequest struct {
	Tenant      string `json:"tenant"`
	Integration string `json:"integration"`
}

// subjectResponse is what the subject route answers: counts per table.
type subjectResponse struct {
	Tables []TableCount `json:"tables"`
}

// Handler serves POST /erasure/v1/subject and POST /erasure/v1/tenant, for the service role only.
// The feature's availability (503 while it is off) is the caller's check; here, a missing database
// still answers 503. Every error has the body {"code": "...", "message": "..."}.
func Handler(e *Eraser, serviceKey func() string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /erasure/v1/subject", serviceRole(serviceKey, e.serveSubject))
	mux.HandleFunc("POST /erasure/v1/tenant", serviceRole(serviceKey, e.serveTenant))
	return mux
}

func serviceRole(serviceKey func() string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := ""
		if serviceKey != nil {
			key = serviceKey()
		}
		if !modes.ServiceRoleBearer(r, key) {
			writeError(w, http.StatusUnauthorized, "service_role_required", "this route needs the service role key")
			return
		}
		next(w, r)
	}
}

func (e *Eraser) serveSubject(w http.ResponseWriter, r *http.Request) {
	var req subjectRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Subject == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "subject is required")
		return
	}
	rep, err := e.Subject(r.Context(), req.Tenant, req.Subject)
	if err != nil {
		e.fail(w, err)
		return
	}
	writeJSON(w, subjectResponse{Tables: rep.Tables})
}

func (e *Eraser) serveTenant(w http.ResponseWriter, r *http.Request) {
	var req tenantRequest
	if !decode(w, r, &req) {
		return
	}
	if req.Tenant == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "tenant is required")
		return
	}
	rep, err := e.Tenant(r.Context(), req.Tenant, req.Integration)
	if err != nil {
		e.fail(w, err)
		return
	}
	writeJSON(w, rep)
}

// fail answers an eraser error. A failure is logged with its cause (which names a table or a column,
// never a value) and answered without it.
func (e *Eraser) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrUnavailable):
		w.Header().Set("Retry-After", "30")
		writeError(w, http.StatusServiceUnavailable, "integrations_unavailable", "integrations are not available on this server")
	case errors.Is(err, ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
	default:
		e.log.WithFields(logrus.Fields{"op": "erase"}).WithError(err).Error("erasure failed")
		writeError(w, http.StatusInternalServerError, "erasure_failed", "the erasure did not finish; it is safe to send it again. See the server log")
	}
}

// decode reads a JSON object body into dst, refusing unknown keys, and answers 400 itself on failure.
func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "the body must be a JSON object with string fields tenant and subject (or integration)")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(body)
}

// writeError replies in the error shape every route of the server uses.
func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message})
}

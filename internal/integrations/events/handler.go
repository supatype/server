// Package events receives signed inbound events. It verifies the signature, picks out the delivery
// id, topic and tenant the definition names, stores the delivery once and answers. No user code
// runs here: a processor reads the stored rows later.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/utilities"
)

// Connected says whether a tenant already has a stored connection for an integration. Only a
// tenant that does may arrive through a header the signature does not cover.
type Connected interface {
	Has(ctx context.Context, integration, tenant string) (bool, error)
}

// Inserter stores a delivery. It reports false when the delivery id was already stored.
type Inserter interface {
	InsertEvent(ctx context.Context, ev store.NewEvent) (bool, error)
}

// NoConnections is the Connected used until connections are stored: no tenant has one, so no
// unsigned tenant is accepted.
type NoConnections struct{}

// Has always reports false.
func (NoConnections) Has(context.Context, string, string) (bool, error) { return false, nil }

type handler struct {
	set       func() *spec.Set
	store     func() Inserter
	secrets   spec.Secrets
	connected Connected
	held      HeldSecret
	log       *logrus.Entry
	now       func() time.Time
}

// HeldSecret reads the signing secret kept with an integration's connection. It reports false when
// none is kept, and the definition's own setting is used then.
type HeldSecret func(ctx context.Context, integration string) (string, bool, error)

// Option adds an optional part to the handler.
type Option func(*handler)

// WithClock sets the clock the timestamp signature style reads. The default is time.Now.
func WithClock(now func() time.Time) Option { return func(h *handler) { h.now = now } }

// WithHeldSecret makes a secret kept with the connection the one events are checked against.
func WithHeldSecret(held HeldSecret) Option { return func(h *handler) { h.held = held } }

// Handler serves POST /events/v1/{integration}. The route pattern must name the path value
// "integration". store is read per request so the service can hand it over once it is open.
func Handler(set func() *spec.Set, st func() Inserter, secrets spec.Secrets, known Connected, opts ...Option) http.Handler {
	if known == nil {
		known = NoConnections{}
	}
	h := &handler{set: set, store: st, secrets: secrets, connected: known,
		log: logrus.WithField("component", "integrations.events"), now: time.Now}
	for _, o := range opts {
		o(h)
	}
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("integration")
	it, ev, ok := h.definition(name)
	if !ok {
		utilities.WriteCodeMessage(w, http.StatusNotFound, "unknown_integration", "no such integration")
		return
	}
	secrets, err := h.signingSecrets(r.Context(), name, ev)
	if err != nil {
		h.log.WithField("integration", name).WithError(err).Error("no event secret to check the signature with")
		utilities.WriteCodeMessage(w, http.StatusServiceUnavailable, "secret_missing", "the signing secret is not set on this server")
		return
	}
	raw, bad := readBody(w, r, ev.EffectiveMaxBytes())
	if bad != nil {
		utilities.WriteCodeMessage(w, bad.status, bad.code, bad.message)
		return
	}
	if !h.verified(w, name, ev, secrets, r.Header, raw) {
		return
	}
	h.accept(w, r, it, ev, raw)
}

// signingSecrets are the secrets a delivery may be signed with. One kept with the connection is the
// only one: a setting left behind from before must not keep opening the door.
func (h *handler) signingSecrets(ctx context.Context, name string, ev *spec.Events) ([]string, error) {
	if h.held != nil {
		secret, ok, err := h.held(ctx, name)
		if err != nil {
			return nil, err
		}
		if ok {
			return []string{secret}, nil
		}
	}
	return ev.Signature.Secret.Values(h.secrets)
}

// definition finds the integration and its events part. A style this server does not build is
// logged and treated as an absent part.
func (h *handler) definition(name string) (spec.Integration, *spec.Events, bool) {
	it, ok := h.set().Integration(name)
	if !ok || it.Events == nil {
		return spec.Integration{}, nil, false
	}
	if _, built := verifiers[it.Events.Signature.Style]; built {
		return it, it.Events, true
	}
	h.log.Errorf("integration %s: %s is not available in this server", name, it.Events.Signature.Style)
	return spec.Integration{}, nil, false
}

// readBody reads the raw body up to limit bytes. A non-nil refusal means the body was turned away.
func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, *refusal) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		return raw, nil
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return nil, &refusal{http.StatusRequestEntityTooLarge, "too_large", "the request body is over the size limit"}
	}
	return nil, &refusal{http.StatusBadRequest, "unreadable_body", "the request body could not be read"}
}

func (h *handler) verified(w http.ResponseWriter, name string, ev *spec.Events, secrets []string, header http.Header, raw []byte) bool {
	err := Verify(ev.Signature, secrets, header, raw, h.now())
	if err == nil {
		return true
	}
	h.log.WithField("integration", name).Warn("event refused: " + err.Error())
	utilities.WriteCodeMessage(w, http.StatusUnauthorized, "invalid_signature", "the signature does not match")
	return false
}

// accept runs after the signature held: it reads the parts, stores the delivery and answers.
func (h *handler) accept(w http.ResponseWriter, r *http.Request, it spec.Integration, ev *spec.Events, raw []byte) {
	body, err := decodeBody(raw)
	if err != nil {
		utilities.WriteCodeMessage(w, http.StatusUnsupportedMediaType, "not_json", "the body is not JSON")
		return
	}
	row, refusal := h.read(r, it, ev, body)
	if refusal != nil {
		utilities.WriteCodeMessage(w, refusal.status, refusal.code, refusal.message)
		return
	}
	row.Body = json.RawMessage(raw)
	row.Headers = storedHeaders(ev, r.Header)
	inserted, err := h.store().InsertEvent(r.Context(), *row)
	if err != nil {
		h.log.WithError(err).WithField("integration", it.Name).Error("event not stored")
		utilities.WriteCodeMessage(w, http.StatusServiceUnavailable, "integrations_unavailable", "the event could not be stored, try again")
		return
	}
	h.log.WithFields(logrus.Fields{"integration": it.Name, "event_id": row.EventID, "duplicate": !inserted}).Debug("event received")
	utilities.WriteJSONNoStore(w, http.StatusOK, map[string]bool{"received": true, "duplicate": !inserted})
}

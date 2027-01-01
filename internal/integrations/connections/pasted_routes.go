package connections

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/utilities"
)

const (
	maxPastedBody = 8 << 10
	maxPastedKey  = 1 << 10
	// maxShownMessage bounds the reason a setup hook gives that is passed on.
	maxShownMessage = 600
)

// CatchUpStore is the part of the sync state the pasted connection routes read and move.
type CatchUpStore interface {
	CatchUp(ctx context.Context, integration, tenant string) (*store.CatchUpState, error)
	CatchUpNow(ctx context.Context, integration, tenant string) error
}

// PastedRoutes serves the connection of an integration whose key a person pastes into Studio. Every
// route takes the service role, which Studio's proxy gives only to those who administer the project.
// No route returns the key.
type PastedRoutes struct {
	Keys       *PastedKeys
	CatchUps   CatchUpStore
	ServiceKey func() string
	// EventsURL is the public address the service sends its events to, and whether the service could
	// reach it: a laptop's address it cannot.
	EventsURL func(integration string) (address string, reachable bool)
	// Actor names the Studio user a request acts for, empty when there is none.
	Actor func(*http.Request) string
	// NonProduction is true on a staging or preview deployment.
	NonProduction bool
}

type pastedStatus struct {
	Integration     string          `json:"integration"`
	Connected       bool            `json:"connected"`
	Display         json.RawMessage `json:"display,omitempty"`
	Details         json.RawMessage `json:"details,omitempty"`
	ConnectedBy     string          `json:"connectedBy,omitempty"`
	ConnectedAt     *time.Time      `json:"connectedAt,omitempty"`
	EncryptionOn    bool            `json:"encryptionOn"`
	EventsURL       string          `json:"eventsUrl"`
	EventsReachable bool            `json:"eventsReachable"`
	// EventSecret is where the secret that signs events comes from: the connection, the project's
	// settings, or nowhere, in which case every event is refused.
	EventSecret string         `json:"eventSecret"`
	CatchUp     *catchUpStatus `json:"catchUp,omitempty"`
	// Leftover says the service still holds what an earlier key set up, to be removed there by hand.
	Leftover bool `json:"leftover,omitempty"`
	// AsksSiteAddress is an integration that needs the address of the project's site, and SiteAddress
	// the one it was given.
	AsksSiteAddress bool   `json:"asksSiteAddress,omitempty"`
	SiteAddress     string `json:"siteAddress,omitempty"`
}

type catchUpStatus struct {
	Status      string     `json:"status"`
	NextAt      time.Time  `json:"nextAt"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
	LastError   string     `json:"lastError,omitempty"`
}

// ServeHTTP answers GET (how the connection stands), PUT (connect or replace the key) and DELETE
// (disconnect) on /integrations/v1/connections/{integration}.
func (p *PastedRoutes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	integration, conn, ok := p.admitted(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodPut:
		p.put(w, r, integration, conn)
	case http.MethodDelete:
		leftover, err := p.Keys.disconnect(r.Context(), integration, conn.Setup)
		p.finish(w, r, integration, leftover, err)
	default:
		p.finish(w, r, integration, false, nil)
	}
}

// List serves GET /integrations/v1/connections: every integration of the project that takes a pasted
// key, in name order, and how each stands.
func (p *PastedRoutes) List(w http.ResponseWriter, r *http.Request) {
	if !p.isService(w, r) {
		return
	}
	out := []pastedStatus{}
	for _, name := range slices.Sorted(maps.Keys(p.Keys.m.set().Integrations)) {
		if _, err := p.Keys.m.pastedSpec(name); err != nil {
			continue
		}
		status, err := p.status(r.Context(), name)
		if err != nil {
			p.refuse(w, name, err)
			return
		}
		out = append(out, status)
	}
	utilities.WriteJSONNoStore(w, http.StatusOK, map[string][]pastedStatus{"connections": out})
}

// CatchUp serves POST /integrations/v1/connections/{integration}/catch-up: check the service now.
func (p *PastedRoutes) CatchUp(w http.ResponseWriter, r *http.Request) {
	integration, _, ok := p.admitted(w, r)
	if !ok {
		return
	}
	p.finish(w, r, integration, false, p.CatchUps.CatchUpNow(r.Context(), integration, noTenant))
}

// SetSiteAddress serves PUT /integrations/v1/connections/{integration}/site-address: change the address
// of the project's site and leave the key alone.
func (p *PastedRoutes) SetSiteAddress(w http.ResponseWriter, r *http.Request) {
	integration, conn, ok := p.admitted(w, r)
	if !ok {
		return
	}
	var body struct {
		SiteAddress string `json:"siteAddress"`
	}
	if !readPastedBody(w, r, &body, "siteAddress") {
		return
	}
	p.finish(w, r, integration, false, p.Keys.changeSite(r.Context(), integration, conn, body.SiteAddress))
}

// readPastedBody reads a small JSON body, or answers 400 naming the field it needs. The decoder's own
// error can quote the body, so it is not passed on.
func readPastedBody(w http.ResponseWriter, r *http.Request, into any, field string) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPastedBody))
	dec.DisallowUnknownFields()
	if dec.Decode(into) == nil {
		return true
	}
	utilities.WriteCodeMessage(w, http.StatusBadRequest, "invalid_request", "the body must be JSON with a \""+field+"\"")
	return false
}

func (p *PastedRoutes) isService(w http.ResponseWriter, r *http.Request) bool {
	if modes.ServiceRoleBearer(r, p.ServiceKey()) {
		return true
	}
	utilities.WriteCodeMessage(w, http.StatusUnauthorized, "service_role_required", "this route needs the service role key")
	return false
}

func (p *PastedRoutes) admitted(w http.ResponseWriter, r *http.Request) (string, spec.Connection, bool) {
	if !p.isService(w, r) {
		return "", spec.Connection{}, false
	}
	integration := r.PathValue("integration")
	conn, err := p.Keys.m.pastedSpec(integration)
	if err != nil {
		p.refuse(w, integration, err)
		return "", spec.Connection{}, false
	}
	return integration, conn, true
}

func (p *PastedRoutes) put(w http.ResponseWriter, r *http.Request, integration string, conn spec.Connection) {
	in, ok := p.readKey(w, r, integration, conn)
	if !ok {
		return
	}
	if address, reachable := p.EventsURL(integration); reachable {
		in.eventsURL = address
	}
	in.integration, in.hook, in.actor = integration, conn.Setup, p.Actor(r)
	in.asksSite, in.nonProduction = conn.SiteAddress, p.NonProduction
	leftover, err := p.Keys.connect(r.Context(), in)
	p.finish(w, r, integration, leftover, err)
}

// readKey reads what a person sent, or answers with what is wrong with it.
func (p *PastedRoutes) readKey(w http.ResponseWriter, r *http.Request, integration string, conn spec.Connection) (pastedKey, bool) {
	var body struct {
		Key         string `json:"key"`
		EventSecret string `json:"eventSecret"`
		SiteAddress string `json:"siteAddress"`
	}
	if !readPastedBody(w, r, &body, "key") {
		return pastedKey{}, false
	}
	in := pastedKey{key: strings.TrimSpace(body.Key), eventSecret: strings.TrimSpace(body.EventSecret)}
	if !isOneWord(in.key) || (in.eventSecret != "" && !isOneWord(in.eventSecret)) {
		utilities.WriteCodeMessage(w, http.StatusBadRequest, "bad_key", "That does not look like a key. Copy it again and paste the whole of it.")
		return pastedKey{}, false
	}
	var err error
	if in.siteAddress, err = askedSite(conn, body.SiteAddress); err != nil {
		p.refuse(w, integration, err)
		return pastedKey{}, false
	}
	return in, true
}

// askedSite is the site address sent beside a key, empty when none was sent or none is asked for.
func askedSite(conn spec.Connection, typed string) (string, error) {
	if !conn.SiteAddress || strings.TrimSpace(typed) == "" {
		return "", nil
	}
	return siteAddress(typed)
}

// isOneWord is true for printable text with no space in it, which every key is.
func isOneWord(s string) bool {
	return s != "" && len(s) <= maxPastedKey && strings.IndexFunc(s, func(c rune) bool { return c <= ' ' || c > '~' }) < 0
}

// finish answers with how the connection stands now, or why the request was refused.
func (p *PastedRoutes) finish(w http.ResponseWriter, r *http.Request, integration string, leftover bool, err error) {
	if err != nil {
		p.refuse(w, integration, err)
		return
	}
	// A change that was made is reported even if its caller has gone.
	status, err := p.status(context.WithoutCancel(r.Context()), integration)
	if err != nil {
		p.refuse(w, integration, err)
		return
	}
	status.Leftover = leftover
	utilities.WriteJSONNoStore(w, http.StatusOK, status)
}

func (p *PastedRoutes) status(ctx context.Context, integration string) (pastedStatus, error) {
	conn, err := p.Keys.m.pastedSpec(integration)
	if err != nil {
		return pastedStatus{}, err
	}
	out := pastedStatus{Integration: integration, Display: conn.Display, EncryptionOn: p.Keys.m.EncryptionOn(), AsksSiteAddress: conn.SiteAddress}
	out.EventsURL, out.EventsReachable = p.EventsURL(integration)
	row, err := p.Keys.m.pastedRow(ctx, integration)
	if err != nil {
		return out, err
	}
	out.EventSecret = p.Keys.m.eventSecretFrom(integration, row)
	if row == nil {
		return out, nil
	}
	out.Connected, out.Details, out.ConnectedAt = true, row.Details, row.ConnectedAt
	out.ConnectedBy, out.SiteAddress = textOr(row.ConnectedBy), textOr(row.SiteAddress)
	run, err := p.CatchUps.CatchUp(ctx, integration, noTenant)
	if err != nil || run == nil {
		return out, err
	}
	out.CatchUp = &catchUpStatus{Status: run.Status, NextAt: run.NextAt, CompletedAt: run.CompletedAt, LastError: textOr(run.LastError)}
	return out, nil
}

// eventSecretFrom says where the secret that signs an integration's events comes from.
func (m *Manager) eventSecretFrom(integration string, row *store.Connection) string {
	if row != nil && row.EventSecretSealed != nil {
		return "connection"
	}
	if it, ok := m.set().Integration(integration); ok && it.Events != nil {
		if _, err := it.Events.Signature.Secret.Values(m.secrets); err == nil {
			return "setting"
		}
	}
	return "none"
}

// refuse answers an error with a code and a message for a person. Only a setup hook's own words are
// passed on; any other error is logged, as its text may name what should not leave the server.
func (p *PastedRoutes) refuse(w http.ResponseWriter, integration string, err error) {
	var no *SetupRefusal
	status, code, message := http.StatusInternalServerError, "internal_error", "The connection could not be changed. Try again."
	switch {
	case errors.As(err, &no):
		status, code, message = http.StatusUnprocessableEntity, "key_refused", "This key was not accepted."
		if no.Message != "" {
			message = shorten(no.Message)
		}
	case errors.Is(err, errSiteAddress):
		status, code, message = http.StatusBadRequest, "bad_site_address", "That does not look like the address of a site. It should look like https://shop.example.com"
	case errors.Is(err, errSiteAddressNeeded):
		status, code, message = http.StatusBadRequest, "site_address_needed", "Give the address of your site too. People are sent back there."
	case errors.Is(err, ErrNotConfigured), errors.Is(err, ErrNotPasted):
		status, code, message = http.StatusNotFound, "integration_not_found", "This project has no integration of that name that takes a key."
	case errors.Is(err, ErrNoConnection):
		status, code, message = http.StatusConflict, "no_connection", "Nothing is connected any more. Reload to see how it stands."
	case errors.Is(err, ErrEncryptionKeyMissing):
		status, code, message = http.StatusConflict, "encryption_off", "Database encryption is off, so a key cannot be kept safely. Turn it on first."
	case errors.Is(err, ErrSetupUnavailable):
		status, code, message = http.StatusServiceUnavailable, "setup_unavailable", "The project's functions did not answer, so the key was not saved. Try again."
	}
	if no == nil {
		p.Keys.m.log.WithField("integration", integration).WithError(err).Warn("pasted connection request refused")
	}
	utilities.WriteCodeMessage(w, status, code, message)
}

func shorten(s string) string {
	if len(s) <= maxShownMessage {
		return s
	}
	return strings.ToValidUTF8(s[:maxShownMessage], "")
}

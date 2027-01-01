package connections

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/supatype/server/internal/integrations/store"
)

// SetupHook calls an integration's setup hook and returns what it answered. A hook that says no is a
// *SetupRefusal. Any other error means it did not answer.
type SetupHook func(ctx context.Context, hook string, payload []byte) (json.RawMessage, error)

// SetupRefusal is a setup hook saying no, with the reason it gave for a person to read.
type SetupRefusal struct{ Message string }

func (e *SetupRefusal) Error() string { return "connections: the setup hook refused the key" }

// ErrSetupUnavailable is a setup hook that did not answer.
var ErrSetupUnavailable = errors.New("connections: the setup hook did not answer")

// errSetupAnswer is a setup hook answering something that cannot be used, or that would show a secret.
var errSetupAnswer = errors.New("connections: the setup hook gave an answer that cannot be used")

const (
	setupConnect    = "connect"
	setupDisconnect = "disconnect"
)

// setupRequest is what a setup hook receives. EventsURL is where the service should send its events,
// empty when it could not reach this project. Events are the topics the project listens to.
// EventSecret is one the person supplied themselves. NonProduction is true on a staging or preview
// deployment, where a hook can turn away a key that moves real money.
type setupRequest struct {
	Action        string          `json:"action"`
	Integration   string          `json:"integration"`
	Key           string          `json:"key"`
	EventsURL     string          `json:"eventsUrl,omitempty"`
	Events        []string        `json:"events,omitempty"`
	EventSecret   string          `json:"eventSecret,omitempty"`
	NonProduction bool            `json:"nonProduction,omitempty"`
	State         json.RawMessage `json:"state,omitempty"`
}

// setupAnswer is what connecting returns: the secret that signs events, what may be shown about the
// connection, and what the hook needs back to undo its work.
type setupAnswer struct {
	EventSecret string          `json:"eventSecret"`
	Details     json.RawMessage `json:"details"`
	State       json.RawMessage `json:"state"`
}

// pastedKey is a key a person asked to connect.
type pastedKey struct {
	integration, hook, key, eventSecret, eventsURL, actor string
	// siteAddress is empty to keep the one the connection already has. asksSite is an integration that
	// cannot do without one.
	siteAddress             string
	asksSite, nonProduction bool
}

// PastedKeys connects, replaces and disconnects the keys people paste.
type PastedKeys struct {
	m     *Manager
	setup SetupHook
}

// NewPastedKeys wires the setup hook to a manager.
func NewPastedKeys(m *Manager, setup SetupHook) *PastedKeys { return &PastedKeys{m: m, setup: setup} }

// connect has the setup hook check the key and prepare the outside service, then stores it. A key
// that cannot be stored has the hook's work undone. leftover is true when this replaced a key whose
// own setup could not be undone, which a person then has to finish by hand.
func (p *PastedKeys) connect(ctx context.Context, in pastedKey) (leftover bool, err error) {
	// Turned away before the key goes anywhere, not after the service was changed for it.
	if !p.m.EncryptionOn() {
		return false, ErrEncryptionKeyMissing
	}
	if err := p.needsSite(ctx, in); err != nil {
		return false, err
	}
	answer, err := p.callConnect(ctx, in)
	if err != nil {
		return false, err
	}
	// The service has been changed for this key. The person closing the page must not stop it half way.
	ctx = context.WithoutCancel(ctx)
	row, err := p.save(ctx, in, answer)
	if err != nil {
		return false, errors.Join(err, p.undo(ctx, in.integration, in.hook, in.key, answer.State))
	}
	if row.Replaced == nil {
		return false, nil
	}
	return p.undoRow(ctx, in.hook, row.Replaced) != nil, nil
}

// needsSite refuses a first key that comes without the site address its integration asks for. A key
// that replaces another needs none: the connection keeps the address it has.
func (p *PastedKeys) needsSite(ctx context.Context, in pastedKey) error {
	if !in.asksSite || in.siteAddress != "" {
		return nil
	}
	row, err := p.m.pastedRow(ctx, in.integration)
	if err != nil {
		return err
	}
	if row == nil {
		return errSiteAddressNeeded
	}
	return nil
}

func (p *PastedKeys) callConnect(ctx context.Context, in pastedKey) (setupAnswer, error) {
	raw, err := p.call(ctx, in.hook, setupRequest{
		Action: setupConnect, Integration: in.integration, Key: in.key, EventsURL: in.eventsURL,
		Events: p.m.set().Topics(in.integration), EventSecret: in.eventSecret, NonProduction: in.nonProduction,
	})
	if err != nil {
		return setupAnswer{}, err
	}
	var out setupAnswer
	if json.Unmarshal(raw, &out) != nil {
		return setupAnswer{}, errSetupAnswer
	}
	if err := out.check(in.key); err != nil {
		// What the hook did is undone as far as its own answer allows.
		return setupAnswer{}, errors.Join(err, p.undo(context.WithoutCancel(ctx), in.integration, in.hook, in.key, out.State))
	}
	return out, nil
}

// check refuses an answer whose readable parts are not objects or carry a secret: they are stored
// plain, and the details are shown in Studio.
func (a setupAnswer) check(key string) error {
	for _, part := range []json.RawMessage{a.Details, a.State} {
		if len(part) == 0 {
			continue
		}
		var object map[string]any
		if json.Unmarshal(part, &object) != nil {
			return fmt.Errorf("%w: details and state must be objects", errSetupAnswer)
		}
		if bytes.Contains(part, []byte(key)) || (a.EventSecret != "" && bytes.Contains(part, []byte(a.EventSecret))) {
			return fmt.Errorf("%w: details and state must not hold a secret", errSetupAnswer)
		}
	}
	return nil
}

func (p *PastedKeys) save(ctx context.Context, in pastedKey, a setupAnswer) (*store.Connection, error) {
	return p.m.Save(ctx, SaveRequest{
		Integration: in.integration, Tenant: noTenant, KeyKind: "pasted", Key: in.key, EventSecret: a.EventSecret,
		Pasted: &store.PastedDetails{Details: a.Details, SetupState: a.State, ConnectedBy: in.actor, SiteAddress: in.siteAddress},
	})
}

// call sends one request to the hook. The text of a refusal is for a person, so a key it repeats is
// taken out first.
func (p *PastedKeys) call(ctx context.Context, hook string, req setupRequest) (json.RawMessage, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	raw, err := p.setup(ctx, hook, payload)
	var no *SetupRefusal
	if errors.As(err, &no) {
		return nil, &SetupRefusal{Message: redact(no.Message, req.Key, req.EventSecret)}
	}
	return raw, err
}

func redact(text string, secrets ...string) string {
	for _, s := range secrets {
		if s != "" {
			text = strings.ReplaceAll(text, s, "***")
		}
	}
	return text
}

func (p *PastedKeys) undo(ctx context.Context, integration, hook, key string, state json.RawMessage) error {
	_, err := p.call(ctx, hook, setupRequest{Action: setupDisconnect, Integration: integration, Key: key, State: state})
	if err != nil {
		p.m.log.WithField("integration", integration).WithError(err).Warn("what was set up for a connection could not be undone")
	}
	return err
}

// undoRow undoes the setup of a stored connection with its own key.
func (p *PastedKeys) undoRow(ctx context.Context, hook string, row *store.Connection) error {
	key, err := p.m.openKey(row.Integration, row)
	if err != nil {
		p.m.log.WithField("integration", row.Integration).WithError(err).Warn("a connection's old key could not be opened to undo its setup")
		return err
	}
	return p.undo(ctx, row.Integration, hook, key, row.SetupState)
}

// disconnect undoes the setup and deletes the key. The key is deleted even when the undoing fails,
// as it may be dead already: leftover then says a person has to finish it by hand. It reports
// ErrNoConnection when nothing was connected, or someone else changed it meanwhile.
func (p *PastedKeys) disconnect(ctx context.Context, integration, hook string) (leftover bool, err error) {
	row, err := p.m.pastedRow(ctx, integration)
	if err != nil {
		return false, err
	}
	if row == nil {
		return false, ErrNoConnection
	}
	ctx = context.WithoutCancel(ctx)
	// Deleted first: were it the other way round, a failed delete would leave a key in use that
	// hears of no events.
	removed, err := p.m.store.RemovePasted(ctx, row)
	if err != nil {
		return false, err
	}
	if !removed {
		return false, ErrNoConnection
	}
	return p.undoRow(ctx, hook, row) != nil, nil
}

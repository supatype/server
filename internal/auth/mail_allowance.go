package auth

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// prepaidSendTTL is how long a send handed to the send-email hook stays paid for.
const prepaidSendTTL = time.Minute

type sendKey [sha256.Size]byte

// prepaidSends remembers the messages that were counted against the email limit
// before they were handed to the send-email hook, so that the built-in receiver
// does not count the same message a second time. Each entry is used once.
type prepaidSends struct {
	mu      sync.Mutex
	expires map[sendKey][]time.Time
}

func (p *prepaidSends) add(key sendKey, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.expires == nil {
		p.expires = make(map[sendKey][]time.Time)
	}
	for k, list := range p.expires {
		if !list[len(list)-1].After(now) {
			delete(p.expires, k)
		}
	}
	p.expires[key] = append(unexpired(p.expires[key], now), now.Add(prepaidSendTTL))
}

// unexpired drops the expired entries from the front of list, which is in the
// order they were added and so in the order they expire.
func unexpired(list []time.Time, now time.Time) []time.Time {
	for len(list) > 0 && !list[0].After(now) {
		list = list[1:]
	}
	return list
}

// take uses up one unexpired entry for key and reports whether there was one.
func (p *prepaidSends) take(key sendKey, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	list := unexpired(p.expires[key], now)
	found := len(list) > 0
	if found {
		list = list[1:]
	}
	if len(list) == 0 {
		delete(p.expires, key)
	} else {
		p.expires[key] = list
	}
	return found
}

// hookSendKey identifies one message by who it goes to and what it carries,
// including its one-time codes.
func (a *API) hookSendKey(in *v0hooks.SendEmailInput) (sendKey, error) {
	body, err := json.Marshal(struct {
		To   []string
		Data any
	}{a.mailRecipients(in.User, inboundEmailParams(in.EmailData)), in.EmailData})
	if err != nil {
		return sendKey{}, err
	}
	return sha256.Sum256(body), nil
}

// takeEmailSendAllowance counts one email against the send limit.
func (a *API) takeEmailSendAllowance(r *http.Request) error {
	// if the number of events is set to zero, we immediately apply rate limits.
	// Otherwise every send counts, whether or not the project asks for
	// confirmations: a project with them off still sends invitations, recovery,
	// magic links, one-time codes and email changes through the same sender.
	if a.config.RateLimitEmailSent.Events != 0 && a.limiterOpts.Email.Allow() {
		return nil
	}
	emailRateLimitCounter.Add(
		r.Context(),
		1,
		metric.WithAttributeSet(attribute.NewSet(attribute.String("path", r.URL.Path))),
	)
	return EmailRateLimitExceeded
}

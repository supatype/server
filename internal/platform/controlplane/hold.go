package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// SignInHold is what the control plane says about new sign-ins for a
// project's organisation.
//
// An organisation that is held to its plan's allowances (Free, or a paid plan
// with its spend cap on) and has reached its monthly active users takes no new
// users for the rest of the month. People already counted this month carry on.
type SignInHold struct {
	// Held is true while the organisation takes no new users.
	Held bool `json:"held"`
	// Counted is true when the person asked about is already counted this
	// month, and so may sign in while the organisation is held.
	Counted bool `json:"counted"`
}

// SignInHold asks whether projectRef's organisation takes new users this
// month and, when member is not empty, whether that person (their MAU dedupe
// key) is counted already.
func (c *Client) SignInHold(ctx context.Context, projectRef, member string) (SignInHold, error) {
	path := "/internal/projects/" + url.PathEscape(projectRef) + "/mau-hold"
	if member != "" {
		path += "/" + url.PathEscape(member)
	}
	req, err := c.request(ctx, http.MethodGet, path)
	if err != nil {
		return SignInHold{}, err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return SignInHold{}, err
	}
	defer drain(res)
	if res.StatusCode != http.StatusOK {
		return SignInHold{}, statusError("sign-in hold", res.StatusCode)
	}
	var hold SignInHold
	if err := json.NewDecoder(res.Body).Decode(&hold); err != nil {
		return SignInHold{}, err
	}
	return hold, nil
}

// HoldLookup is the part of Client a HoldCache needs.
type HoldLookup interface {
	SignInHold(ctx context.Context, projectRef, member string) (SignInHold, error)
}

// DefaultHoldTTL is how long a gateway trusts the held state. It bounds how
// long a lifted hold (an upgrade, the spend cap turned off, a new month) takes
// to reach sign-ins.
const DefaultHoldTTL = 30 * time.Second

// HoldCache remembers whether a project's organisation is held, so sign-ins do
// not each ask the control plane. A gateway serves one project, so it keeps one
// answer.
//
// A lookup that fails reads as not held and is remembered like any answer: the
// control plane being unreachable must never stop anyone signing in, and must
// not be asked again on every sign-in either.
type HoldCache struct {
	Lookup HoldLookup
	// TTL is how long an answer is trusted.
	TTL time.Duration
	// Now is overridable for tests.
	Now func() time.Time
	// OnFailure, when set, is told of each lookup that failed. A failure is
	// remembered like an answer, so it is told at most once per TTL.
	OnFailure func(projectRef string, err error)

	mu    sync.Mutex
	held  bool
	until time.Time
}

func (c *HoldCache) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *HoldCache) ttl() time.Duration {
	if c.TTL > 0 {
		return c.TTL
	}
	return DefaultHoldTTL
}

// Held reports whether projectRef's organisation takes no new users now.
func (c *HoldCache) Held(ctx context.Context, projectRef string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.now().Before(c.until) {
		return c.held
	}
	hold, err := c.Lookup.SignInHold(ctx, projectRef, "")
	c.held = err == nil && hold.Held
	c.until = c.now().Add(c.ttl())
	if err != nil && c.OnFailure != nil {
		c.OnFailure(projectRef, err)
	}
	return c.held
}

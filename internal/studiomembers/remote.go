package studiomembers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	// remoteTimeout bounds one call to the control plane. A Studio request waits on
	// this, so a slow control plane must fail closed quickly.
	remoteTimeout = 2 * time.Second

	// remoteTTL is how long an answer is kept, a role and "no role" alike. A role
	// change or an unlink on the control plane can therefore take up to this long
	// to apply on this gateway.
	remoteTTL = 30 * time.Second

	// remoteMaxEntries bounds the cache, so a stream of distinct subjects cannot
	// grow it without limit.
	remoteMaxEntries = 10000

	// remoteMaxBody bounds how much of an answer is read.
	remoteMaxBody = 4096
)

type remoteAnswer struct {
	role    string
	expires time.Time
}

// RemoteRoles resolves a Studio role by asking the Cloud control plane, for a
// member who has no `_supatype.studio_members` row in this project.
//
// Every failure (transport, status, body) is "no role": access that cannot be
// positively established is denied. Failures are not cached, so a control plane
// that comes back is believed at once; answers (200) are cached for 30 seconds.
type RemoteRoles struct {
	url    string
	token  string
	client *http.Client
	now    func() time.Time

	mu    sync.Mutex
	cache map[string]remoteAnswer
}

// NewRemoteRoles builds the lookup. token is sent as a bearer and never logged.
func NewRemoteRoles(baseURL, token string) *RemoteRoles {
	return &RemoteRoles{
		url:    strings.TrimSpace(baseURL),
		token:  strings.TrimSpace(token),
		client: &http.Client{Timeout: remoteTimeout},
		now:    time.Now,
		cache:  make(map[string]remoteAnswer),
	}
}

// Lookup returns the role the control plane reports for userID, if any.
func (r *RemoteRoles) Lookup(userID string) (string, bool) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", false
	}
	if role, hit := r.cached(userID); hit {
		return role, role != ""
	}
	role, err := r.fetch(userID)
	if err != nil {
		logrus.WithError(err).Warn("studiomembers: control plane role lookup failed, denying Studio access")
		return "", false
	}
	r.store(userID, role)
	return role, role != ""
}

func (r *RemoteRoles) cached(userID string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.cache[userID]
	if !ok || !r.now().Before(a.expires) {
		delete(r.cache, userID)
		return "", false
	}
	return a.role, true
}

func (r *RemoteRoles) store(userID, role string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.cache) >= remoteMaxEntries {
		r.evictLocked()
	}
	r.cache[userID] = remoteAnswer{role: role, expires: r.now().Add(remoteTTL)}
}

// evictLocked drops expired entries, and one arbitrary entry if none had expired.
func (r *RemoteRoles) evictLocked() {
	now := r.now()
	for k, a := range r.cache {
		if !now.Before(a.expires) {
			delete(r.cache, k)
		}
	}
	for k := range r.cache {
		if len(r.cache) < remoteMaxEntries {
			return
		}
		delete(r.cache, k)
	}
}

// fetch asks the control plane. An empty role with a nil error means "not a member".
func (r *RemoteRoles) fetch(userID string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), remoteTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.url+queryJoin(r.url)+"user_id="+url.QueryEscape(userID), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Accept", "application/json")

	resp, err := r.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", &statusError{code: resp.StatusCode}
	}
	var body struct {
		Role *string `json:"role"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, remoteMaxBody)).Decode(&body); err != nil {
		return "", err
	}
	if body.Role == nil {
		return "", nil
	}
	return strings.TrimSpace(*body.Role), nil
}

func queryJoin(rawURL string) string {
	if strings.Contains(rawURL, "?") {
		return "&"
	}
	return "?"
}

type statusError struct{ code int }

func (e *statusError) Error() string {
	return "control plane answered status " + http.StatusText(e.code)
}

// WithFallback tries local first and asks remote only when local has no role, so
// a project's own membership row always wins.
func WithFallback(local, remote func(string) (string, bool)) func(string) (string, bool) {
	return func(userID string) (string, bool) {
		if role, ok := local(userID); ok {
			return role, true
		}
		return remote(userID)
	}
}

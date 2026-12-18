// Package jwtsecret holds the project's JWT secret and, for a bounded window after a rotation, the
// secret it replaced.
//
// SUPATYPE_JWT_SECRET is the current secret: everything is signed with it. SUPATYPE_JWT_SECRET_PREVIOUS
// is "<unix expiry>:<old secret>". Until that instant a verifier accepts a signature made with either;
// from that instant the old secret is refused. The expiry travels in the value itself, so no job has to
// remove the old secret for it to stop working. A value that does not parse is ignored (the old secret
// is not trusted), never guessed at.
package jwtsecret

import (
	"strconv"
	"strings"
	"time"
)

// Set is a current secret plus an optional previous one that stays valid until a deadline.
// The zero Set holds no secret.
type Set struct {
	current  string
	previous string
	until    time.Time
	now      func() time.Time
}

// Just is a Set with a current secret and no previous one.
func Just(current string) Set { return Set{current: current} }

// New builds a Set from the two environment values. now may be nil for the wall clock.
func New(current, previousSpec string, now func() time.Time) Set {
	s := Set{current: current, now: now}
	s.previous, s.until = parsePrevious(previousSpec)
	return s
}

// parsePrevious reads "<unix expiry>:<secret>". It returns an empty secret when the value is blank or malformed.
func parsePrevious(spec string) (string, time.Time) {
	spec = strings.TrimSpace(spec)
	unix, secret, found := strings.Cut(spec, ":")
	if !found || secret == "" {
		return "", time.Time{}
	}
	sec, err := strconv.ParseInt(unix, 10, 64)
	if err != nil {
		return "", time.Time{}
	}
	return secret, time.Unix(sec, 0)
}

// FormatPrevious is the value SUPATYPE_JWT_SECRET_PREVIOUS takes for secret valid until expiry.
func FormatPrevious(secret string, expiry time.Time) string {
	return strconv.FormatInt(expiry.Unix(), 10) + ":" + secret
}

// Current is the secret to sign with. It is the only one anything is ever signed with.
func (s Set) Current() string { return s.current }

// Empty reports whether there is no current secret, which is a misconfiguration for a verifier.
func (s Set) Empty() bool { return strings.TrimSpace(s.current) == "" }

func (s Set) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Accepted lists the secrets a signature may verify under right now: the current one, then the previous
// one while its window is open. It is evaluated on every call, so a window that closes mid-process
// takes effect without a restart.
func (s Set) Accepted() []string {
	if s.Empty() {
		return nil
	}
	out := []string{s.current}
	if s.previous != "" && s.clock().Before(s.until) {
		out = append(out, s.previous)
	}
	return out
}

// Try runs verify with each accepted secret, current first, and returns nil at the first that passes.
// With none accepted it returns errNone; otherwise it returns the error from the current secret.
func (s Set) Try(verify func(secret string) error) error {
	accepted := s.Accepted()
	if len(accepted) == 0 {
		return errNone
	}
	var first error
	for i, secret := range accepted {
		err := verify(secret)
		if err == nil {
			return nil
		}
		if i == 0 {
			first = err
		}
	}
	return first
}

type noSecretError struct{}

func (noSecretError) Error() string { return "no JWT secret configured" }

var errNone error = noSecretError{}

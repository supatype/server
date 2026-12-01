package cimd

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// CacheLifetime is how long a fetched document may be reused, read from its HTTP cache headers and
// clamped to [MinCacheTTL, MaxCacheTTL]. no-store, no-cache and a missing or unreadable lifetime all
// fall to the minimum: the server keeps a short cache whatever the client asks for, which also
// bounds how often one URL can make the server fetch.
func CacheLifetime(h http.Header, now time.Time) time.Duration {
	ttl, ok := maxAge(h.Get("Cache-Control"))
	if !ok {
		if exp, err := http.ParseTime(h.Get("Expires")); err == nil {
			ttl, ok = exp.Sub(now), true
		}
	}
	if !ok {
		return MinCacheTTL
	}
	if age, err := strconv.ParseInt(strings.TrimSpace(h.Get("Age")), 10, 64); err == nil && age > 0 {
		ttl -= time.Duration(age) * time.Second
	}
	return clampTTL(ttl)
}

func clampTTL(ttl time.Duration) time.Duration {
	if ttl < MinCacheTTL {
		return MinCacheTTL
	}
	if ttl > MaxCacheTTL {
		return MaxCacheTTL
	}
	return ttl
}

// maxAge reads max-age from a Cache-Control value. ok is false when the header does not set a usable
// lifetime, and for no-store and no-cache, which leave none.
func maxAge(cacheControl string) (time.Duration, bool) {
	var ttl time.Duration
	found := false
	for _, directive := range strings.Split(cacheControl, ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(directive), "=")
		switch strings.ToLower(name) {
		case "no-store", "no-cache":
			return 0, false
		case "max-age":
			secs, err := strconv.ParseInt(strings.Trim(value, `"`), 10, 64)
			if err != nil || secs < 0 {
				return 0, false
			}
			// Clamp before converting so a huge value cannot overflow a Duration.
			if secs > int64(MaxCacheTTL/time.Second) {
				secs = int64(MaxCacheTTL / time.Second)
			}
			ttl, found = time.Duration(secs)*time.Second, true
		}
	}
	return ttl, found
}

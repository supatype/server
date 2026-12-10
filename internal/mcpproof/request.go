package mcpproof

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"time"
)

// MaxBodyBytes is the largest request body a verifier reads to hash. A larger body is refused: the
// proof has to cover every byte that is forwarded.
const MaxBodyBytes = 16 << 20

// VerifyRequest checks r's proof for the call r makes with token and tenant. It reads r.Body once,
// hashes those bytes and puts the same bytes back as r.Body, so what a handler or proxy forwards
// afterwards is exactly what the proof covered. It reads nothing when key or header cannot verify
// anything. cache may be nil.
func VerifyRequest(cache *ReplayCache, key string, r *http.Request, tenant, token string, now time.Time) bool {
	header := r.Header.Get(Header)
	if strings.TrimSpace(key) == "" || header == "" {
		return false
	}
	body, ok := takeBody(r)
	if !ok {
		return false
	}
	c := Call{Method: r.Method, Target: r.URL.RequestURI(), Tenant: tenant, Token: token, Body: body}
	return VerifyOnce(cache, key, header, c, now)
}

// takeBody reads r.Body in full (up to MaxBodyBytes) and replaces it with a reader over the same bytes.
func takeBody(r *http.Request) ([]byte, bool) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, true
	}
	orig := r.Body
	b, err := io.ReadAll(io.LimitReader(orig, MaxBodyBytes+1))
	_ = orig.Close()
	if err != nil || len(b) > MaxBodyBytes {
		return nil, false
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	return b, true
}

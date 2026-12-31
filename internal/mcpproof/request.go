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

// VerifyRequestV2 is VerifyRequest for a caller that accepts only a v2 proof: one with a nonce and a body
// hash. A legacy v1 proof is refused before anything is read or remembered. Relayed admission uses it, as a
// relayed call may carry a body and a write, which v1 does not cover.
func VerifyRequestV2(cache *ReplayCache, key string, r *http.Request, tenant, token string, now time.Time) bool {
	if p, ok := parse(r.Header.Get(Header)); !ok || !p.v2 {
		return false
	}
	return VerifyRequest(cache, key, r, tenant, token, now)
}

// Body is a request body held in memory. Whoever needs its bytes takes them as they are, with no copy.
type Body struct {
	*bytes.Reader
	held []byte
}

// NewBody is a body over b, which nobody may change afterwards.
func NewBody(b []byte) *Body { return &Body{Reader: bytes.NewReader(b), held: b} }

// Bytes is the whole body, however much of it has been read.
func (b *Body) Bytes() []byte { return b.held }

// Close does nothing: the connection the bytes came from is not the body's any more.
func (b *Body) Close() error { return nil }

// takeBody reads r.Body in full (up to MaxBodyBytes) and replaces it with a reader over the same bytes.
func takeBody(r *http.Request) ([]byte, bool) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, true
	}
	if held, ok := r.Body.(*Body); ok {
		return held.Bytes(), true
	}
	orig := r.Body
	b, err := io.ReadAll(io.LimitReader(orig, MaxBodyBytes+1))
	_ = orig.Close()
	if err != nil || len(b) > MaxBodyBytes {
		return nil, false
	}
	r.Body = NewBody(b)
	return b, true
}

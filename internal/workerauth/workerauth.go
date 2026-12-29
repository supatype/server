// Package workerauth signs the calls the server makes to the functions worker of its own accord.
//
// The worker serves hooks and its `_` routes only to a call signed with the project's secret
// (SUPATYPE_WORKER_SECRET). The secret itself is never sent. What is sent is
//
//	X-Supatype-Worker-Signature: v1.<unix seconds>.<nonce>.<signature>
//
// where the nonce is 16 random bytes and the signature an HMAC-SHA256 under the secret, both in
// lowercase hex, of these joined by newlines:
//
//	supatype-worker-call-v1, seconds, nonce, METHOD, path, query
//
// The path is the escaped one the request line carries, and the query is without its "?", empty when
// there is none. The body is NOT signed, because bodies stream. The worker takes a signature once,
// within 60 seconds of its time (call-signature.ts in packages/functions-worker), so function code that
// sees one has nothing it can use again.
//
// A request the server forwards for a caller is never signed: Strip takes away whatever the caller
// sent. Every signed call goes through Client, since net/http carries a custom header to wherever a
// redirect points.
package workerauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Header carries the signature. The worker removes it before any function or hook sees the request.
const Header = "X-Supatype-Worker-Signature"

// callDomain keeps a signature made here from meaning anything to another check under the same secret.
const callDomain = "supatype-worker-call-v1"

// Client returns the HTTP client of a call that carries the header. It follows no redirect: a worker
// that answers one is pointing this server somewhere the project did not configure, so the 3xx is the
// answer. It has no timeout; a caller bounds its request with a context.
func Client() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Sign signs a call this server makes, for its method and address as they are now. Call it last,
// before the request is sent, and again for each attempt: the worker refuses a signature it has seen.
// net/http may itself send a GET again on a new connection when a kept one turns out to be closed, but
// only with no answer begun, which a worker that is still running and took the first always begins.
// With no secret configured nothing is added, and the worker refuses the call.
func Sign(req *http.Request, secret string) {
	// The worker reads its secret trimmed.
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:]) // It never fails: the program is ended when there is no randomness.
	req.Header.Set(Header, signature(secret, time.Now().Unix(), hex.EncodeToString(nonce[:]), req))
}

// signature is the header's value for req, signed at the given time with the given nonce.
func signature(secret string, seconds int64, nonce string, req *http.Request) string {
	at := strconv.FormatInt(seconds, 10)
	// RequestURI is what net/http writes on the request line.
	path, query, _ := strings.Cut(req.URL.RequestURI(), "?")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strings.Join([]string{callDomain, at, nonce, req.Method, path, query}, "\n")))
	return strings.Join([]string{"v1", at, nonce, hex.EncodeToString(mac.Sum(nil))}, ".")
}

// Strip removes the header from a request being forwarded for a caller.
func Strip(req *http.Request) {
	req.Header.Del(Header)
}

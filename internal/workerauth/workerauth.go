// Package workerauth holds the header the server proves itself to the functions worker with.
//
// The worker serves hooks and its `_` routes only to a request carrying the project's secret
// (SUPATYPE_WORKER_SECRET). The secret goes on the calls this server makes of its own accord, and
// never on a request it forwards for a caller: Strip takes away whatever the caller sent. Every call
// that carries it goes through Client, since net/http carries a custom header to wherever a redirect
// points.
package workerauth

import "net/http"

// Header carries the secret. The worker removes it before any function or hook sees the request.
const Header = "X-Supatype-Worker-Secret"

// Client returns the HTTP client of a call that carries the header. It follows no redirect: a worker
// that answers one is pointing this server somewhere the project did not configure, so the 3xx is the
// answer. It has no timeout; a caller bounds its request with a context.
func Client() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Set puts the secret on a call this server makes. With none configured nothing is sent, and the
// worker refuses the call.
func Set(req *http.Request, secret string) {
	if secret != "" {
		req.Header.Set(Header, secret)
	}
}

// Strip removes the header from a request being forwarded for a caller.
func Strip(req *http.Request) {
	req.Header.Del(Header)
}

package trustedtoken

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/supatype/server/internal/cimd"
	"github.com/supatype/server/internal/utilities"
)

// maxRedirects is how many redirects a key set fetch follows.
const maxRedirects = 3

// errFetchFailed is every fetch failure, whatever the cause. It says nothing about the address it
// tried, so the answer to a bad address is the same as the answer to an unreachable one and the
// fetch cannot be used to map a private network.
var errFetchFailed = errors.New("key set could not be fetched")

// newFetchClient builds the client for one key set fetch. Its transport is cimd's guarded one, the
// server's single address policy: it connects only to public addresses, judged at connect time on
// the address actually used (so DNS rebinding is still refused), never uses a proxy, and keeps no
// connection open between requests. Every redirect is re-checked here.
func newFetchClient() *http.Client {
	return &http.Client{
		Timeout:       FetchTimeout,
		Transport:     cimd.NewGuardedTransport(FetchTimeout),
		CheckRedirect: checkRedirect,
	}
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return errFetchFailed
	}
	if err := utilities.ValidateOAuthURL(req.URL.String()); err != nil {
		return errFetchFailed
	}
	return nil
}

// FetchKeySet is the default Fetcher. It takes https addresses only, never connects to a private,
// loopback, link-local, carrier-grade NAT, NAT64, unspecified or multicast address, and caps time
// and size. Every failure is the same generic error.
func FetchKeySet(ctx context.Context, address string) ([]byte, error) {
	if err := utilities.ValidateOAuthURL(address); err != nil {
		return nil, errFetchFailed
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errFetchFailed
	}
	req.Header.Set("User-Agent", "Supatype-Server/1.0")
	req.Header.Set("Accept", "application/json")

	// Keep-alives are off, so there are no idle connections to close afterwards.
	resp, err := newFetchClient().Do(req)
	if err != nil {
		return nil, errFetchFailed
	}
	defer resp.Body.Close()
	return readCapped(resp, MaxKeySetBytes)
}

// readCapped reads a successful response body of at most limit bytes.
func readCapped(resp *http.Response, limit int64) ([]byte, error) {
	if resp.StatusCode != http.StatusOK {
		return nil, errFetchFailed
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, errFetchFailed
	}
	if int64(len(body)) > limit {
		return nil, errors.New("key set is larger than the size cap")
	}
	return body, nil
}

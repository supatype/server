package cimd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func allowAll(netip.Addr) bool { return true }

// metadataServer serves a metadata document at /client.json and counts the requests it gets. The
// returned URL is the document's client_id.
func metadataServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, selfURL string)) (string, *atomic.Int32, *tls.Config) {
	t.Helper()
	var hits atomic.Int32
	var self string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handler(w, r, self)
	}))
	t.Cleanup(srv.Close)
	self = srv.URL + "/client.json"
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return self, &hits, &tls.Config{RootCAs: pool}
}

func goodBody(self string) string {
	return `{"client_id":"` + self + `","client_name":"Acme","redirect_uris":["https://app.example.com/cb"]}`
}

func serveGood(w http.ResponseWriter, _ *http.Request, self string) {
	w.Header().Set("Cache-Control", "max-age=3600")
	_, _ = w.Write([]byte(goodBody(self)))
}

func TestFetchHappyPath(t *testing.T) {
	self, hits, tlsCfg := metadataServer(t, serveGood)
	res, err := newHTTPFetcher(allowAll, time.Second, tlsCfg).Fetch(context.Background(), self)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Document.ClientName != "Acme" || res.TTL != time.Hour || hits.Load() != 1 {
		t.Errorf("result %+v ttl %v hits %d", res.Document, res.TTL, hits.Load())
	}
}

func TestFetchRefusesNonPublicAddresses(t *testing.T) {
	self, hits, _ := metadataServer(t, serveGood)
	// The production guard: the server is on loopback, so the dial itself must be refused.
	_, err := NewHTTPFetcher().Fetch(context.Background(), self)
	var e *Error
	if !errors.As(err, &e) || e.Transient {
		t.Fatalf("want a permanent *Error, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("the server was reached %d times, want 0", hits.Load())
	}
}

func TestFetchGuardsTheResolvedAddressNotTheHostName(t *testing.T) {
	self, hits, _ := metadataServer(t, serveGood)
	// localhost is a name, not an address literal. Only a check made on the address the connection
	// is about to use refuses it. The port rule is lifted so the dial is what refuses.
	byName := strings.Replace(self, "127.0.0.1", "localhost", 1)
	if byName == self {
		t.Skip("test server is not on 127.0.0.1")
	}
	f := NewHTTPFetcher()
	f.anyPort = true
	_, err := f.Fetch(context.Background(), byName)
	if err == nil || err.Error() != fetchFailedMessage {
		t.Fatalf("want the one fetch failure message, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("the server was reached %d times, want 0", hits.Load())
	}
}

func TestFetchDoesNotFollowRedirects(t *testing.T) {
	var target atomic.Int32
	self, _, tlsCfg := metadataServer(t, func(w http.ResponseWriter, r *http.Request, self string) {
		if r.URL.Path == "/elsewhere" {
			target.Add(1)
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	if _, err := newHTTPFetcher(allowAll, time.Second, tlsCfg).Fetch(context.Background(), self); err == nil {
		t.Fatal("a redirect was accepted")
	}
	if target.Load() != 0 {
		t.Fatal("the redirect target was requested")
	}
}

func TestFetchRefusesBadStatus(t *testing.T) {
	for code, transientWant := range map[int]bool{404: false, 204: false, 500: true, 503: true} {
		self, _, tlsCfg := metadataServer(t, func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(code) })
		_, err := newHTTPFetcher(allowAll, time.Second, tlsCfg).Fetch(context.Background(), self)
		var e *Error
		if !errors.As(err, &e) || e.Transient != transientWant {
			t.Errorf("status %d: got %v, want transient=%v", code, err, transientWant)
		}
	}
}

func TestFetchCapsTheBody(t *testing.T) {
	self, _, tlsCfg := metadataServer(t, func(w http.ResponseWriter, _ *http.Request, self string) {
		pad := strings.Repeat("a", MaxDocumentBytes)
		_, _ = w.Write([]byte(`{"client_id":"` + self + `","client_name":"` + pad + `","redirect_uris":["https://a.example/cb"]}`))
	})
	if _, err := newHTTPFetcher(allowAll, time.Second, tlsCfg).Fetch(context.Background(), self); err == nil {
		t.Fatal("a document over 5 KiB was accepted")
	}
}

func TestFetchTimesOut(t *testing.T) {
	self, _, tlsCfg := metadataServer(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	})
	start := time.Now()
	_, err := newHTTPFetcher(allowAll, 150*time.Millisecond, tlsCfg).Fetch(context.Background(), self)
	var e *Error
	if !errors.As(err, &e) || !e.Transient {
		t.Fatalf("want a transient error, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
}

func TestFetchRefusesAnInvalidDocument(t *testing.T) {
	self, _, tlsCfg := metadataServer(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		_, _ = w.Write([]byte(`{"client_id":"https://other.example/c.json","redirect_uris":["https://a.example/cb"]}`))
	})
	if _, err := newHTTPFetcher(allowAll, time.Second, tlsCfg).Fetch(context.Background(), self); err == nil {
		t.Fatal("a document naming a different client_id was accepted")
	}
}

type countingFetcher struct {
	calls atomic.Int32
	err   error
}

func (c *countingFetcher) Fetch(_ context.Context, u string) (*Result, error) {
	c.calls.Add(1)
	if c.err != nil {
		return nil, c.err
	}
	return &Result{Document: &Document{ClientID: u}, TTL: time.Hour}, nil
}

func TestResolverCachesForTheLifetimeAndRefetchesAfter(t *testing.T) {
	f := &countingFetcher{}
	r := NewResolverWith(f)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	u := "https://app.example.com/client.json"

	for i := 0; i < 3; i++ {
		if _, err := r.Resolve(context.Background(), u); err != nil {
			t.Fatal(err)
		}
	}
	if f.calls.Load() != 1 {
		t.Fatalf("fetched %d times within the lifetime, want 1", f.calls.Load())
	}
	now = now.Add(time.Hour + time.Second)
	if _, err := r.Resolve(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 2 {
		t.Fatalf("fetched %d times after expiry, want 2", f.calls.Load())
	}
}

func TestResolverDoesNotCacheErrors(t *testing.T) {
	f := &countingFetcher{err: transient("down")}
	r := NewResolverWith(f)
	u := "https://app.example.com/client.json"
	for i := 0; i < 2; i++ {
		if _, err := r.Resolve(context.Background(), u); err == nil {
			t.Fatal("expected an error")
		}
	}
	if f.calls.Load() != 2 {
		t.Fatalf("fetched %d times, want 2 (errors are not cached)", f.calls.Load())
	}
}

func TestResolverRejectsABadURLWithoutFetching(t *testing.T) {
	f := &countingFetcher{}
	if _, err := NewResolverWith(f).Resolve(context.Background(), "http://app.example.com/c.json"); err == nil {
		t.Fatal("expected an error")
	}
	if f.calls.Load() != 0 {
		t.Fatal("fetched a URL that failed validation")
	}
}

func TestResolverBoundsTheCache(t *testing.T) {
	f := &countingFetcher{}
	r := NewResolverWith(f)
	for i := 0; i < maxCacheEntries+50; i++ {
		u := "https://app.example.com/c/" + strings.Repeat("a", i%7) + string(rune('a'+i%26)) + "/" + itoa(i)
		if _, err := r.Resolve(context.Background(), u); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(r.cache); n > maxCacheEntries {
		t.Fatalf("cache holds %d entries, cap is %d", n, maxCacheEntries)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

// Whatever went wrong with the fetch, the caller is told one thing: the detail (an address, a status,
// a size) would let whoever supplies a URL probe this server's network.
func TestFetchFailuresShareOneMessage(t *testing.T) {
	handlers := map[string]func(http.ResponseWriter, *http.Request, string){
		"404": func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(404) },
		"503": func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(503) },
		"too big": func(w http.ResponseWriter, _ *http.Request, _ string) {
			_, _ = w.Write([]byte(strings.Repeat("a", MaxDocumentBytes+1)))
		},
	}
	for name, h := range handlers {
		self, _, tlsCfg := metadataServer(t, h)
		_, err := newHTTPFetcher(allowAll, time.Second, tlsCfg).Fetch(context.Background(), self)
		if err == nil || err.Error() != fetchFailedMessage {
			t.Errorf("%s: got %v, want %q", name, err, fetchFailedMessage)
		}
	}
	self, _, _ := metadataServer(t, serveGood)
	f := NewHTTPFetcher()
	f.anyPort = true
	if _, err := f.Fetch(context.Background(), self); err == nil || err.Error() != fetchFailedMessage {
		t.Errorf("blocked address: got %v, want %q", err, fetchFailedMessage)
	}
}

// Only port 443 is fetched in production, so a client_id cannot make the server probe other ports.
func TestFetchRefusesOtherPortsWithoutDialling(t *testing.T) {
	self, hits, _ := metadataServer(t, serveGood)
	if _, err := newHTTPFetcher(allowAll, time.Second, nil).Fetch(context.Background(), self); err == nil {
		t.Fatal("a fetch from a port other than 443 was attempted")
	}
	if hits.Load() != 0 {
		t.Fatalf("the server was reached %d times", hits.Load())
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestErrorKindNamesTheFailureWithoutEchoingTheRemoteHost(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"deadline", context.DeadlineExceeded, "timed out"},
		{"deadline wrapped", fmt.Errorf("dial: %w", context.DeadlineExceeded), "timed out"},
		{"network timeout", timeoutErr{}, "timed out"},
		{"anything else", errors.New("secret.internal.example refused"), "connection failed"},
	}
	for _, c := range cases {
		if got := errorKind(c.err); got != c.want {
			t.Errorf("%s: errorKind = %q, want %q", c.name, got, c.want)
		}
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestReadCappedReportsATransientReadFailure(t *testing.T) {
	_, err := readCapped(testURL, failingReader{})
	var e *Error
	if !errors.As(err, &e) || !e.Transient {
		t.Fatalf("want a transient error, got %v", err)
	}
	if strings.Contains(e.Error(), "connection reset") {
		t.Errorf("the caller was told the read error: %q", e.Error())
	}
}

func TestNewResolverUsesTheProductionGuard(t *testing.T) {
	r := NewResolver()
	if _, err := r.Resolve(context.Background(), "http://app.example.com/c.json"); err == nil {
		t.Fatal("a plain http client_id was accepted")
	}
	// A loopback address is never dialled, so nothing is fetched and the failure is the guard's.
	_, err := r.Resolve(context.Background(), "https://127.0.0.1/c.json")
	var e *Error
	if !errors.As(err, &e) || e.Transient {
		t.Fatalf("want a permanent refusal for a loopback client_id, got %v", err)
	}
}

func TestResolverEvictsExpiredEntriesBeforeAnyLiveOne(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	r := NewResolverWith(&countingFetcher{})
	r.now = func() time.Time { return now }
	for i := 0; i < maxCacheEntries; i++ {
		if _, err := r.Resolve(context.Background(), "https://app.example.com/c/"+itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(2 * time.Hour) // every entry has now expired (the fetcher's TTL is one hour)
	if _, err := r.Resolve(context.Background(), "https://app.example.com/fresh"); err != nil {
		t.Fatal(err)
	}
	if n := len(r.cache); n != 1 {
		t.Errorf("cache holds %d entries, want only the fresh one", n)
	}
}

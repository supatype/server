package mcpserver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
)

// versionGateway is a gateway holding one key version per tenant. It admits a call proved under that
// version's key and refuses any other as 401 naming the version, the way internal/gateway does.
type versionGateway struct {
	t       *testing.T
	master  []byte
	mu      sync.Mutex
	version int
	// refuseWith overrides the header value on a refusal (so a test can send a bad or a lower one); "" uses version.
	refuseWith string
	bodies     []string
	proofs     int
}

func (g *versionGateway) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	g.bodies = append(g.bodies, string(body))
	g.proofs++
	tenant := r.Header.Get(modes.TenantHeader)
	call := mcpproof.Call{Method: r.Method, Target: r.URL.RequestURI(), Tenant: tenant, Token: "tok", Body: body}
	if mcpproof.Verify(mcpproof.TenantKeyVersion(g.master, tenant, g.version), r.Header.Get(mcpproof.Header), call, time.Now()) {
		w.WriteHeader(http.StatusOK)
		return
	}
	v := g.refuseWith
	if v == "" {
		v = strconv.Itoa(g.version)
	}
	w.Header().Set(mcpproof.KeyVersionHeader, v)
	w.WriteHeader(http.StatusUnauthorized)
}

func newVersionGateway(t *testing.T, version int) (*versionGateway, *httptest.Server) {
	g := &versionGateway{t: t, master: []byte("0123456789abcdef0123456789abcdef"), version: version}
	srv := httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(srv.Close)
	return g, srv
}

func callVia(up HTTPUpstream, url string) (UpstreamResponse, error) {
	return up.Do(context.Background(), UpstreamRequest{
		Gateway: url, Token: "tok", TenantHeaders: kongHeaders(testTenant), Method: http.MethodPost, Path: "/x", Body: []byte(`{"a":1}`),
	})
}

func TestACallIsRetriedOnceAfterAKeyVersionBump(t *testing.T) {
	g, srv := newVersionGateway(t, 3)
	keys := NewDerivedGatewayKeys(g.master, 0)
	up := HTTPUpstream{Keys: keys}
	resp, err := callVia(up, srv.URL)
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("status %d, err %v, want 200 after one retry", resp.Status, err)
	}
	if g.proofs != 2 || g.bodies[0] != `{"a":1}` || g.bodies[1] != g.bodies[0] {
		t.Fatalf("calls %d, bodies %q: want two with the same body bytes", g.proofs, g.bodies)
	}
	if keys.Version(string(testTenant)) != 3 {
		t.Fatalf("version cached %d, want 3", keys.Version(string(testTenant)))
	}
	if _, err := callVia(up, srv.URL); err != nil || g.proofs != 3 {
		t.Fatalf("a later call retried again: %d calls, err %v", g.proofs, err)
	}
}

func TestNoRetryForAnEqualLowerOrMalformedVersion(t *testing.T) {
	for name, header := range map[string]string{
		"equal": "1", "lower": "0", "negative": "-4", "not a number": "three", "signed": "+9", "leading zero": "07",
		"huge": "99999999999999", "empty": " ",
	} {
		g, srv := newVersionGateway(t, 2) // refuses the version-1 proof
		g.refuseWith = header
		keys := NewDerivedGatewayKeys(g.master, 0)
		resp, err := callVia(HTTPUpstream{Keys: keys}, srv.URL)
		if err != nil || resp.Status != http.StatusUnauthorized || g.proofs != 1 {
			t.Errorf("%s: status %d, %d calls, err %v, want one 401", name, resp.Status, g.proofs, err)
		}
		if keys.Version(string(testTenant)) != 1 {
			t.Errorf("%s: version cached %d, want 1", name, keys.Version(string(testTenant)))
		}
	}
}

// A gateway that keeps raising the version is asked at most twice, and a 200 that names a version is ignored.
func TestAtMostOneRetry(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set(mcpproof.KeyVersionHeader, strconv.Itoa(calls+1))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	resp, err := callVia(HTTPUpstream{Keys: NewDerivedGatewayKeys([]byte("m"), 0)}, srv.URL)
	if err != nil || resp.Status != http.StatusUnauthorized || calls != 2 {
		t.Fatalf("status %d, %d calls, err %v, want 401 after exactly 2 calls", resp.Status, calls, err)
	}
	calls = 0
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set(mcpproof.KeyVersionHeader, "9")
	}))
	t.Cleanup(ok.Close)
	if _, err := callVia(HTTPUpstream{Keys: NewDerivedGatewayKeys([]byte("m"), 0)}, ok.URL); err != nil || calls != 1 {
		t.Fatalf("a 200 naming a version was retried: %d calls, err %v", calls, err)
	}
}

func TestAFixedGatewayKeyIsNeverRetried(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set(mcpproof.KeyVersionHeader, "5")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	resp, err := callVia(HTTPUpstream{Keys: FixedGatewayKey("self-host-key")}, srv.URL)
	if err != nil || resp.Status != http.StatusUnauthorized || calls != 1 {
		t.Fatalf("status %d, %d calls, err %v, want one 401", resp.Status, calls, err)
	}
}

func TestKeyVersionsNeverLowerAndStartAtOne(t *testing.T) {
	keys := NewDerivedGatewayKeys([]byte("m"), 0)
	if keys.Version("t") != 1 || keys.KeyFor("t") != mcpproof.TenantKey([]byte("m"), "t") {
		t.Fatal("an unknown tenant is not at version 1")
	}
	keys.Learn("t", 4)
	keys.Learn("t", 2)
	keys.Learn("t", 1)
	if keys.Version("t") != 4 || keys.KeyFor("t") != mcpproof.TenantKeyVersion([]byte("m"), "t", 4) {
		t.Fatalf("version %d, want 4", keys.Version("t"))
	}
}

func TestKeyVersionCacheIsBoundedAndEvictsTheLeastRecentlyUsed(t *testing.T) {
	keys := NewDerivedGatewayKeys([]byte("m"), 3)
	for i := 1; i <= 3; i++ {
		keys.Learn(fmt.Sprintf("t%d", i), 5)
	}
	keys.Version("t1") // t1 is now the most recent, t2 the oldest
	keys.Learn("t4", 5)
	if keys.versions.size() != 3 {
		t.Fatalf("size %d, want 3", keys.versions.size())
	}
	if keys.Version("t2") != 1 || keys.Version("t1") != 5 || keys.Version("t4") != 5 {
		t.Fatalf("t1 %d t2 %d t4 %d: want 5, 1 (evicted), 5", keys.Version("t1"), keys.Version("t2"), keys.Version("t4"))
	}
	for i := 0; i < 10000; i++ {
		keys.Learn(fmt.Sprintf("many%d", i), 2)
	}
	if keys.versions.size() != 3 {
		t.Fatalf("size %d after many tenants, want 3", keys.versions.size())
	}
}

func TestKeyVersionsAreSafeForConcurrentUse(t *testing.T) {
	g, srv := newVersionGateway(t, 4)
	keys := NewDerivedGatewayKeys(g.master, 8)
	up := HTTPUpstream{Keys: keys}
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			keys.Learn(fmt.Sprintf("other%d", i), 2+i%3)
			if resp, err := callVia(up, srv.URL); err != nil || resp.Status != http.StatusOK {
				t.Errorf("status %d, err %v", resp.Status, err)
			}
		}(i)
	}
	wg.Wait()
	if keys.Version(string(testTenant)) != 4 {
		t.Fatalf("version %d, want 4", keys.Version(string(testTenant)))
	}
}

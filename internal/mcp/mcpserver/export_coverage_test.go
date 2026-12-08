package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The exported helpers are what the app MCP is built on, so each is held to what it promises, in
// this package, whatever the app MCP's own tests happen to reach.

func TestExportedLimiterCapsPerKey(t *testing.T) {
	l := NewLimiter[string](1)
	release, ok := l.Acquire("a")
	if !ok {
		t.Fatal("the first call was refused")
	}
	if _, ok := l.Acquire("a"); ok {
		t.Fatal("a second call for the same key got past a cap of 1")
	}
	if giveB, ok := l.Acquire("b"); !ok {
		t.Fatal("another key shares the cap")
	} else {
		giveB()
	}
	release()
	if _, ok := l.Acquire("a"); !ok {
		t.Fatal("the slot was not given back")
	}
	if none := NewLimiter[string](0); none != nil {
		t.Fatal("a cap below 1 means no limiter")
	}
}

func TestExportedTTLCacheExpiresEntries(t *testing.T) {
	now := time.Now()
	c := NewTTLCache[string, int](4, func() time.Time { return now })
	c.Put("k", 7, c.Now().Add(time.Minute))
	if v, ok := c.Get("k"); !ok || v != 7 {
		t.Fatalf("Get = %d, %v", v, ok)
	}
	now = now.Add(2 * time.Minute)
	if _, ok := c.Get("k"); ok {
		t.Fatal("an expired entry was served")
	}
}

func TestHeadersHashDependsOnTheHeaders(t *testing.T) {
	a := Identity{TenantHeaders: http.Header{"X-Tenant": {"one"}}}
	b := Identity{TenantHeaders: http.Header{"X-Tenant": {"two"}}}
	if a.HeadersHash() != (Identity{TenantHeaders: http.Header{"X-Tenant": {"one"}}}).HeadersHash() {
		t.Fatal("the same headers hashed differently")
	}
	if a.HeadersHash() == b.HeadersHash() {
		t.Fatal("different headers hashed the same")
	}
}

func TestRedactRemovesTheTokenOnlyWhenThereIsOne(t *testing.T) {
	if got := Redact("bearer abc123 failed", "abc123"); got != "bearer [redacted] failed" {
		t.Fatalf("got %q", got)
	}
	if got := Redact("nothing to hide", ""); got != "nothing to hide" {
		t.Fatalf("got %q", got)
	}
}

func TestTrimBodyShortensALongGatewayAnswer(t *testing.T) {
	if got := TrimBody([]byte("  short  ")); got != "short" {
		t.Fatalf("got %q", got)
	}
	long := TrimBody([]byte(strings.Repeat("x", 5000)))
	if len(long) >= 5000 {
		t.Fatalf("a long body was passed on whole: %d bytes", len(long))
	}
}

func TestGatewayDownKeepsOnlyThePausedAndUnreachableErrors(t *testing.T) {
	if got := GatewayDown(ErrProjectPaused); got != ErrProjectPaused {
		t.Fatalf("got %v", got)
	}
	if got := GatewayDown(ErrGatewayUnreachable); got != ErrGatewayUnreachable {
		t.Fatalf("got %v", got)
	}
	if got := GatewayDown(http.ErrHandlerTimeout); got != nil {
		t.Fatalf("got %v, want nil for any other error", got)
	}
}

func TestWriteJSONErrorCarriesTheStatusCodeAndMessage(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSONError(rec, http.StatusTeapot, "short_and_stout", "here is my handle")
	body := rec.Body.String()
	if rec.Code != http.StatusTeapot || !strings.Contains(body, `"short_and_stout"`) || !strings.Contains(body, "here is my handle") {
		t.Fatalf("= %d %s", rec.Code, body)
	}
}

func TestFilterOperatorsIsACopy(t *testing.T) {
	ops := FilterOperators()
	if len(ops) == 0 {
		t.Fatal("no operators")
	}
	ops[0] = "mutated"
	if FilterOperators()[0] == "mutated" {
		t.Fatal("the caller changed the allow-list")
	}
}

func TestBuildListQueryAppliesTheListRules(t *testing.T) {
	limit, offset := 5, 10
	q, err := BuildListQuery("Task", []string{"id", "status"}, map[string]string{"status": "eq.open"}, "id.desc", &limit, &offset)
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("status") != "eq.open" || q.Get("order") != "id.desc" || q.Get("limit") != "5" || q.Get("offset") != "10" {
		t.Fatalf("query = %v", q)
	}
	if _, err := BuildListQuery("Task", []string{"id"}, map[string]string{"nope": "eq.1"}, "", nil, nil); err == nil {
		t.Fatal("a filter on a field the model does not have was accepted")
	}
}

func TestParseTotalReadsTheContentRange(t *testing.T) {
	if got := ParseTotal(http.Header{"Content-Range": {"0-9/42"}}); got == nil || *got != 42 {
		t.Fatalf("got %v", got)
	}
	if got := ParseTotal(http.Header{}); got != nil {
		t.Fatalf("got %v, want nil", got)
	}
}

func TestMaxListLimitIsOneHundred(t *testing.T) {
	if MaxListLimit != 100 {
		t.Fatalf("MaxListLimit = %d", MaxListLimit)
	}
}

func TestHostOfAnUnparseableOriginIsEmpty(t *testing.T) {
	if got := hostOf("http://[::1"); got != "" {
		t.Fatalf("hostOf = %q", got)
	}
	if got := hostOf("HTTPS://App.Example:8443/x"); got != "app.example:8443" {
		t.Fatalf("hostOf = %q", got)
	}
}

func TestRequestOriginFallsBackToThePlatformForAnUnusableHost(t *testing.T) {
	const platform = "https://p1.example"
	for _, host := range []string{"evil.example/x", ":8443", "u@p1.example", "p1.example?x=1", "bad host"} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = host
		if got := requestOrigin(r, platform, ""); got != platform {
			t.Errorf("host %q gave origin %q, want the platform origin", host, got)
		}
	}
	if got := requestOrigin(httptest.NewRequest(http.MethodGet, "/", nil), "not an origin", ""); got != "not an origin" {
		t.Fatalf("got %q", got)
	}
}

func TestArrivedOnRecognisesOnlyThePlatformHost(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Host = "P1.example:443"
	if !arrivedOn(r, "https://p1.example") {
		t.Fatal("the platform host, in another spelling, was not recognised")
	}
	r.Host = "other.example"
	if arrivedOn(r, "https://p1.example") {
		t.Fatal("another host was taken for the platform's")
	}
	if arrivedOn(r, "not an origin") {
		t.Fatal("a platform origin that is not one matched a request")
	}
}

func TestOwnsOriginIsThePlatformOriginOrAListedHost(t *testing.T) {
	cases := []struct {
		name string
		p    Project
		want bool
	}{
		{"the platform origin", Project{Origin: "https://p1.example", Issuer: "https://p1.example/auth/v1"}, true},
		{"a listed host", Project{Origin: "https://app.acme.test", Issuer: "https://p1.example/auth/v1", Hosts: "https://app.acme.test"}, true},
		{"an unlisted host", Project{Origin: "https://evil.test", Issuer: "https://p1.example/auth/v1"}, false},
		{"no origin", Project{Issuer: "https://p1.example/auth/v1"}, false},
	}
	for _, tc := range cases {
		if got := tc.p.OwnsOrigin(); got != tc.want {
			t.Errorf("%s: OwnsOrigin = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTenantHeadersOfIsTheExportedCopy(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set(forwardedHeaders[0], "proj1")
	r.Header.Set("X-Unrelated", "no")
	got := TenantHeadersOf(r)
	if got.Get(forwardedHeaders[0]) != "proj1" || got.Get("X-Unrelated") != "" {
		t.Fatalf("got %v", got)
	}
}

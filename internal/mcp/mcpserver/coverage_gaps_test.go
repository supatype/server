package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gofrs/uuid"
	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
)

func editorToolSet(up Upstream) (toolSet, Caller) {
	perms, _ := permsFor("editor")
	id := Identity{Project: projectOf(testTenant), Sub: "u1", Token: testToken, TenantHeaders: kongHeaders(testTenant)}
	return toolSet{schema: dataModels(), clock: time.Now, upstream: up}, Caller{Identity: id, Role: "editor", Perms: perms}
}

func TestLogAuditorWritesOneStructuredLine(t *testing.T) {
	var buf bytes.Buffer
	log := logrus.New()
	log.SetOutput(&buf)
	log.SetFormatter(&logrus.JSONFormatter{})
	LogAuditor{Log: log}.Record(AuditEntry{
		Sub: "u1", ClientID: "c1", Tenant: testTenant, Tool: "list_records", ActingMode: "studio",
		Duration: 1500 * time.Millisecond, Result: "ok",
	})
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log line %q: %v", buf.String(), err)
	}
	want := map[string]any{
		"audit": "mcp_tool_call", "sub": "u1", "client_id": "c1", "tenant": "proj1",
		"tool": "list_records", "acting_mode": "studio", "duration_ms": float64(1500), "result": "ok",
	}
	for k, v := range want {
		if line[k] != v {
			t.Errorf("%s = %v, want %v", k, line[k], v)
		}
	}
}

func TestAToolSetWithNoUpstreamCannotMakeDataCalls(t *testing.T) {
	ts, c := editorToolSet(nil)
	if _, err := ts.gateway(c, "studio"); !errors.Is(err, errNoUpstream) {
		t.Fatalf("err = %v, want errNoUpstream", err)
	}
}

func TestAnUpstreamFailureReachesTheAgentWithoutTheToken(t *testing.T) {
	ts, c := editorToolSet(failingUpstream{err: errors.New("dial failed for " + testToken)})
	g, err := ts.gateway(c, "studio")
	if err != nil {
		t.Fatal(err)
	}
	_, err = g.table(context.Background(), http.MethodGet, "notes", nil, nil, nil)
	if err == nil || strings.Contains(err.Error(), testToken) || !strings.Contains(err.Error(), "dial failed") {
		t.Fatalf("err = %v, want the failure with the token redacted", err)
	}
}

func TestTrimBodyNeverCutsACharacterInHalf(t *testing.T) {
	// One ASCII byte then two-byte runes puts the cut inside a rune.
	got := trimBody([]byte("x" + strings.Repeat("é", maxErrorBody)))
	if !strings.HasSuffix(got, "... (truncated)") {
		t.Fatalf("a long body must be marked truncated: %q", got[len(got)-20:])
	}
	if !utf8.ValidString(got) {
		t.Fatal("the trimmed body is not valid UTF-8")
	}
	if len(got) > maxErrorBody+len("... (truncated)") {
		t.Fatalf("trimmed body is %d bytes", len(got))
	}
}

func TestGatewayCallsRefuseArgumentsThatCannotBeEncoded(t *testing.T) {
	up := &fakeUpstream{}
	ts, c := editorToolSet(up)
	g, _ := ts.gateway(c, "studio")
	bad := json.RawMessage("{not json")
	if _, err := g.rpc(context.Background(), "create_record", bad); err == nil || !strings.Contains(err.Error(), "create_record") {
		t.Errorf("rpc err = %v", err)
	}
	if _, err := g.direct(context.Background(), http.MethodPost, "/x", bad); err == nil {
		t.Error("direct accepted arguments that cannot be encoded")
	}
	if n := up.count(); n != 0 {
		t.Errorf("%d calls reached the gateway", n)
	}
}

func TestOneRowRefusesAnAnswerWithSeveralRows(t *testing.T) {
	if _, err := oneRow([]byte(`[{"a":1},{"a":2}]`)); err == nil || !strings.Contains(err.Error(), "2") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseOrderWithoutADirection(t *testing.T) {
	m := dataModels()[1]
	got, err := parseOrder(m, "rank")
	if err != nil || got != "rank" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestSchemaOfRefusesATypeItCannotDescribe(t *testing.T) {
	wantPanic(t, "schema for", func() { schemaOf[chan int](nil) })
	wantPanic(t, `no property "nope"`, func() {
		schemaOf[struct{ A string }](shapes{"nope": anyShape("x")})
	})
}

func wantPanic(t *testing.T, contains string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil || !strings.Contains(fmt.Sprint(r), contains) {
			t.Errorf("recovered %v, want a panic mentioning %q", r, contains)
		}
	}()
	fn()
}

func TestDataToolsReportEveryGatewayFailure(t *testing.T) {
	cases := []struct {
		tool string
		args args
		up   *fakeUpstream
	}{
		{"list_records", args{"model": "note"}, (&fakeUpstream{}).reply(200, `{"not":"rows"}`)},
		{"create_record", args{"model": "note", "values": args{"slug": "a"}}, (&fakeUpstream{}).reply(500, `boom`)},
		{"create_record", args{"model": "post", "values": args{"title": "t"}}, (&fakeUpstream{}).reply(500, `boom`)},
		{"create_record", args{"model": "post", "values": args{"title": "t"}}, (&fakeUpstream{}).reply(200, `{}`)},
		{"create_record", args{"model": "post", "values": args{"title": "t"}}, (&fakeUpstream{}).reply(200, `not json`)},
		{"save_draft", args{"model": "post", "id": "p1", "values": args{"body": "b"}}, (&fakeUpstream{}).reply(500, `boom`)},
		{"publish", args{"model": "post", "id": "p1"}, (&fakeUpstream{}).reply(500, `boom`)},
		{"unpublish", args{"model": "post", "id": "p1"}, (&fakeUpstream{}).reply(500, `boom`)},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%d_%s", i, tc.tool), func(t *testing.T) {
			rig := newRig(t, "editor", tc.up, nil)
			rig.fails(t, tc.tool, tc.args)
			if tc.up.count() != 1 {
				t.Errorf("gateway saw %d calls, want 1", tc.up.count())
			}
		})
	}
}

func TestToolsRefuseABlankIDBeforeCallingTheGateway(t *testing.T) {
	up := &fakeUpstream{}
	rig := newRig(t, "editor", up, nil)
	rig.fails(t, "save_draft", args{"model": "post", "id": " ", "values": args{"body": "b"}})
	rig.fails(t, "publish", args{"model": "post", "id": " "})
	rig.fails(t, "unpublish", args{"model": "post", "id": " "})
	rig.fails(t, "list_versions", args{"model": "post", "id": " "})
	rig.fails(t, "preview_link", args{"model": "post", "id": "p1", "ttl": -1})
	if up.count() != 0 {
		t.Fatalf("%d calls reached the gateway", up.count())
	}
}

func TestCreateRecordChecksItsValuesItself(t *testing.T) {
	ts, c := editorToolSet(&fakeUpstream{})
	_, err := createRecord(context.Background(), ts, c, "studio", createRecordInput{
		modelRef: modelRef{Model: "note"}, Values: json.RawMessage(`{}`),
	})
	if err == nil || !strings.Contains(err.Error(), "at least one field") {
		t.Fatalf("err = %v", err)
	}
}

func TestGatewayDownRecognisesARefusedConnection(t *testing.T) {
	if !isRefused(fmt.Errorf("dial: %w", syscall.ECONNREFUSED)) {
		t.Error("ECONNREFUSED is a refused connection")
	}
	if !isRefused(fmt.Errorf("dial: %w", winsockRefused)) {
		t.Error("WSAECONNREFUSED is a refused connection")
	}
	if isRefused(errors.New("timeout")) {
		t.Error("a timeout is not a refused connection")
	}
}

func TestDerivedGatewayKeysGiveNoTenantNoKey(t *testing.T) {
	keys := DerivedGatewayKeys{Master: []byte("master")}
	if keys.KeyFor("") != "" {
		t.Error("a call with no tenant must get no key")
	}
	if keys.KeyFor("proj1") == "" || keys.KeyFor("proj1") == keys.KeyFor("proj2") {
		t.Error("each tenant gets its own key")
	}
}

func TestNoProofIsAddedWithoutAKey(t *testing.T) {
	keys := DerivedGatewayKeys{Master: []byte("master")}
	req := httptest.NewRequest(http.MethodGet, "/x", nil) // no tenant header
	proveGatewayRequest(req, keys, testToken, nil, false, time.Now())
	if got := req.Header.Get(mcpproof.Header); got != "" {
		t.Fatalf("proof %q was added with no tenant", got)
	}
	req.Header.Set(modes.TenantHeader, "proj1")
	proveGatewayRequest(req, keys, testToken, nil, false, time.Now())
	if req.Header.Get(mcpproof.Header) == "" {
		t.Fatal("no proof was added for a call with a tenant")
	}
}

func TestModelsCacheDefaultsItsTTLAndClock(t *testing.T) {
	cache := NewModelsCache(0, nil)
	if cache.ttl != DefaultModelsTTL {
		t.Fatalf("ttl = %v, want %v", cache.ttl, DefaultModelsTTL)
	}
	if cache.entries.now().IsZero() {
		t.Fatal("a nil clock must mean time.Now")
	}
}

func TestTTLCacheDropsExpiredEntriesBeforeAnythingElse(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	c := newTTLCache[string, int](2, func() time.Time { return now })
	c.put("old", 1, now.Add(time.Second))
	c.put("live", 2, now.Add(time.Hour))
	now = now.Add(time.Minute)
	c.put("new", 3, now.Add(time.Hour))
	if _, ok := c.get("old"); ok {
		t.Error("the expired entry survived")
	}
	if v, ok := c.get("live"); !ok || v != 2 {
		t.Error("the live entry was evicted while an expired one could go")
	}
	if c.size() != 2 {
		t.Errorf("size = %d, want 2", c.size())
	}
}

func TestControlPlaneStatusIsNotPausedWhenItCannotTell(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		c      *ControlPlaneStatus
		tenant Tenant
	}{
		{"no url", &ControlPlaneStatus{Token: "t"}, testTenant},
		{"no token", &ControlPlaneStatus{URLTemplate: "http://cp/{tenant}"}, testTenant},
		{"bad ref", &ControlPlaneStatus{URLTemplate: "http://cp/{tenant}", Token: "t"}, "Not A Ref"},
		{"bad url", &ControlPlaneStatus{URLTemplate: "http://cp/\x7f{tenant}", Token: "t"}, testTenant},
		{"no server", &ControlPlaneStatus{URLTemplate: "http://127.0.0.1:1/{tenant}", Token: "t", Client: &http.Client{Timeout: time.Second}}, testTenant},
	}
	for _, tc := range cases {
		if tc.c.IsPaused(ctx, tc.tenant) {
			t.Errorf("%s: reported paused", tc.name)
		}
	}
}

func TestControlPlaneStatusCacheStaysBounded(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	c := &ControlPlaneStatus{Clock: func() time.Time { return now }}
	for i := 0; i < statusCacheLimit; i++ {
		c.remember(Tenant(fmt.Sprintf("p%d", i)), false)
	}
	// Every entry is still live, so the cache must drop arbitrary ones to make room.
	c.remember("fresh", true)
	if len(c.cache) > statusCacheLimit {
		t.Fatalf("%d entries, want at most %d", len(c.cache), statusCacheLimit)
	}
	// Once they have all expired a new answer evicts the expired ones.
	now = now.Add(time.Hour)
	c.remember("later", false)
	if len(c.cache) != 1 {
		t.Fatalf("%d entries, want only the new one", len(c.cache))
	}
}

func TestGatewaySchemaSourceFailures(t *testing.T) {
	ctx := context.Background()
	if _, err := (GatewaySchemaSource{}).Model(ctx, testCaller(testTenant), "post"); err == nil {
		t.Error("a source with no upstream must fail")
	}
	src := GatewaySchemaSource{Upstream: failingUpstream{err: errors.New("reset " + testToken)}}
	_, err := src.Models(ctx, testCaller(testTenant))
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Errorf("err = %v, want the failure without the token", err)
	}
}

func TestMetadataURLOfAnUnparsableOriginIsEmpty(t *testing.T) {
	if got := (Project{Origin: "://no-scheme"}).MetadataURL(); got != "" {
		t.Fatalf("MetadataURL = %q", got)
	}
}

func TestIdentityFromNeedsAVerifiedToken(t *testing.T) {
	if _, ok := identityFrom(context.Background()); ok {
		t.Fatal("a context with no token info has no identity")
	}
}

func TestRequireCallerRefusesARequestWithNoIdentity(t *testing.T) {
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("reached the next handler") })
	rec := httptest.NewRecorder()
	requireCaller(nil, next).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestNoServerIsBuiltForARequestWithoutACaller(t *testing.T) {
	if srv := serverFor(toolSet{})(httptest.NewRequest(http.MethodPost, "/mcp", nil)); srv != nil {
		t.Fatal("a request that no verified caller reached must get no server")
	}
}

func TestUpstreamRefusesARequestItCannotBuild(t *testing.T) {
	_, err := HTTPUpstream{}.Do(context.Background(), UpstreamRequest{Gateway: "http://gw.test", Method: "BAD METHOD", Path: "/x"})
	if err == nil || !strings.Contains(err.Error(), "build the gateway request") {
		t.Fatalf("err = %v", err)
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestReadCappedReportsAReadFailure(t *testing.T) {
	if _, err := ReadCapped(brokenReader{}, 10); err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Fatalf("err = %v", err)
	}
}

func TestRedactWithNoTokenLeavesTheTextAlone(t *testing.T) {
	if got := redact("some text", ""); got != "some text" {
		t.Fatalf("got %q", got)
	}
}

func TestUsageRunPostsOnATickAndKeepsAFailedBatch(t *testing.T) {
	cp, srv := newControlPlane(t)
	cp.setStatus(http.StatusInternalServerError)
	log, hook := test.NewNullLogger()
	u := NewUsageReporter(srv.URL, "tok", log)
	u.Count(testTenant)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { u.Run(ctx, 5*time.Millisecond); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(hook.AllEntries()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	entries := hook.AllEntries()
	if len(entries) == 0 || !strings.Contains(entries[0].Message, "usage not posted") {
		t.Fatalf("log entries = %v, want the failed post warned", entries)
	}
}

func TestUsageFlushFailures(t *testing.T) {
	ctx := context.Background()
	u := NewUsageReporter("http://bad host/", "tok", quietLog())
	u.Count(testTenant)
	if err := u.Flush(ctx); err == nil || !strings.Contains(err.Error(), "build the usage post") {
		t.Errorf("err = %v", err)
	}
	u = NewUsageReporter("http://127.0.0.1:1/", "tok", quietLog())
	u.Count(testTenant)
	if err := u.Flush(ctx); err == nil || !strings.Contains(err.Error(), "post usage") {
		t.Errorf("err = %v", err)
	}
}

func TestUsageFlushFailsWhenNoBatchIDCanBeMade(t *testing.T) {
	defer func(f func() (uuid.UUID, error)) { newBatchID = f }(newBatchID)
	newBatchID = func() (uuid.UUID, error) { return uuid.Nil, errors.New("no entropy") }
	u := NewUsageReporter("http://cp.test/", "tok", quietLog())
	u.Count(testTenant)
	if err := u.Flush(context.Background()); err == nil || !strings.Contains(err.Error(), "usage batch id") {
		t.Fatalf("err = %v", err)
	}
	if len(u.counts) != 1 {
		t.Fatal("the counts must stay for the next flush")
	}
}

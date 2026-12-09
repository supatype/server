package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/modes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

func TestUsageReporterPostsTheSurfaceOfEachCount(t *testing.T) {
	cp, srv := newControlPlane(t)
	u := NewUsageReporter(srv.URL, "tok", quietLog())
	u.Count(testTenant)
	u.CountSurface(testTenant, SurfaceApp)
	u.CountSurface(testTenant, SurfaceApp)
	if err := u.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []usageCount{
		{Tenant: "proj1", Surface: "app", Calls: 2},
		{Tenant: "proj1", Surface: "studio", Calls: 1},
	}
	got := cp.batches[0].Counts
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("counts = %+v, want %+v", got, want)
	}
}

func TestAuditLineCarriesSurfaceModelAndOperation(t *testing.T) {
	var buf bytes.Buffer
	log := logrus.New()
	log.SetOutput(&buf)
	log.SetFormatter(&logrus.JSONFormatter{})
	LogAuditor{Log: log}.Record(AuditEntry{
		Sub: "u1", Tenant: testTenant, Tool: "task_list", Surface: SurfaceApp, Model: "Task", Operation: "read",
		Duration: time.Millisecond, Result: "ok",
	})
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log line %q: %v", buf.String(), err)
	}
	for k, v := range map[string]any{"surface": "app", "model": "Task", "operation": "read"} {
		if line[k] != v {
			t.Errorf("%s = %v, want %v", k, line[k], v)
		}
	}
}

func TestAnAuditEntryWithNoSurfaceIsStudios(t *testing.T) {
	var buf bytes.Buffer
	log := logrus.New()
	log.SetOutput(&buf)
	log.SetFormatter(&logrus.JSONFormatter{})
	LogAuditor{Log: log}.Record(AuditEntry{Tool: "list_records", Result: "ok"})
	var line map[string]any
	_ = json.Unmarshal(buf.Bytes(), &line)
	if line["surface"] != "studio" {
		t.Errorf("surface = %v, want studio", line["surface"])
	}
}

func TestTheVerifyCacheIsKeyedBySurface(t *testing.T) {
	next, _, cv := newCacheRig(nil)
	studio, app := cacheIdentity("tok"), cacheIdentity("tok")
	app.Surface = SurfaceApp
	for _, id := range []Identity{studio, app, studio, app} {
		if _, err := cv.Verify(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	if n := next.calls.Load(); n != 2 {
		t.Fatalf("gateway verifies = %d, want 2: the same token on two surfaces is two entries", n)
	}
}

func TestCORSAnswersAPreflightAndExposesTheChallenge(t *testing.T) {
	h := CORS(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	pre := httptest.NewRecorder()
	h.ServeHTTP(pre, httptest.NewRequest(http.MethodOptions, "/mcp/v1", nil))
	if pre.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d", pre.Code)
	}
	hd := pre.Header()
	if hd.Get("Access-Control-Allow-Origin") != "*" || hd.Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("origin %q credentials %q: any origin, never credentials", hd.Get("Access-Control-Allow-Origin"), hd.Get("Access-Control-Allow-Credentials"))
	}
	for _, name := range []string{"Authorization", "Content-Type", "Mcp-Protocol-Version"} {
		if !bytes.Contains([]byte(hd.Get("Access-Control-Allow-Headers")), []byte(name)) {
			t.Errorf("Allow-Headers %q lacks %s", hd.Get("Access-Control-Allow-Headers"), name)
		}
	}
	real := httptest.NewRecorder()
	h.ServeHTTP(real, httptest.NewRequest(http.MethodPost, "/mcp/v1", nil))
	if real.Code != http.StatusTeapot || real.Header().Get("Access-Control-Expose-Headers") == "" {
		t.Errorf("status %d expose %q", real.Code, real.Header().Get("Access-Control-Expose-Headers"))
	}
}

func TestAKeyExchangeCallIsProvedWithAnEmptyToken(t *testing.T) {
	keys := FixedGatewayKey("gw-key")
	now := time.Now()
	req := httptest.NewRequest(http.MethodPost, "/app-mcp/auth/key", nil)
	req.Header.Set(modes.TenantHeader, "proj1")

	proveGatewayRequest(req, keys, "", nil, false, now)
	if req.Header.Get(mcpproof.Header) != "" {
		t.Fatal("a call with no token is not proved unless it asks to be")
	}
	proveGatewayRequest(req, keys, "", nil, true, now)
	call := mcpproof.Call{Method: http.MethodPost, Target: "/app-mcp/auth/key", Tenant: "proj1", Token: ""}
	if !mcpproof.Verify("gw-key", req.Header.Get(mcpproof.Header), call, now) {
		t.Fatal("the proof does not verify for the call it was made for")
	}
}

func TestABulkAuditLineCarriesTheRecordCountAndOutcomes(t *testing.T) {
	var buf bytes.Buffer
	log := logrus.New()
	log.SetOutput(&buf)
	log.SetFormatter(&logrus.JSONFormatter{})
	LogAuditor{Log: log}.Record(AuditEntry{Sub: "u1", Tenant: testTenant, Tool: "task_bulk", Surface: SurfaceApp, Result: "ok", Records: 3, Outcomes: "created,updated,updated"})
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log line %q: %v", buf.String(), err)
	}
	if line["records"] != float64(3) || line["outcomes"] != "created,updated,updated" {
		t.Errorf("records = %v, outcomes = %v", line["records"], line["outcomes"])
	}
	buf.Reset()
	LogAuditor{Log: log}.Record(AuditEntry{Tool: "task_list", Result: "ok"})
	if strings.Contains(buf.String(), `"records"`) {
		t.Errorf("a call that is not a bulk one logs a record count: %s", buf.String())
	}
}

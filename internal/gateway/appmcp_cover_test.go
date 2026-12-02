package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) { return 0, errors.New("the connection went away") }

// The arguments of a tool call that cannot be read are the caller's error, not a crash.
func TestAToolCallWhoseBodyCannotBeReadIsInvalidInput(t *testing.T) {
	a := &appMCP{}
	tool := proxy.AppMCPTool{Name: "t", Input: []byte(`{"type":"object","properties":{}}`)}
	req := httptest.NewRequest(http.MethodPost, "/app-mcp/tools/t", brokenBody{})
	rec := httptest.NewRecorder()
	if _, _, ok := a.readToolInput(rec, req, tool); ok || rec.Code != http.StatusBadRequest {
		t.Errorf("ok=%v status %d %s, want 400", ok, rec.Code, rec.Body)
	}
}

// A function that sends a short body and hangs up is a bad gateway, not an answer.
func TestAFunctionThatHangsUpMidAnswerIsABadGateway(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, "abc")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer stub.Close()
	m := toolManifest()
	a := &appMCP{
		cfg:         &config.Config{FunctionsWorkerURL: stub.URL},
		manifestFor: func(*http.Request) *proxy.RouteManifest { return m },
		toolHTTP:    &http.Client{Timeout: 2 * time.Second},
	}
	req := httptest.NewRequest(http.MethodPost, "/app-mcp/tools/summarise_week", nil)
	rec := httptest.NewRecorder()
	tool, _ := m.MCPApp.Tool("summarise_week")
	a.callFunction(rec, toolCall{tool: tool, req: req, body: []byte("{}")})
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status %d %s, want 502", rec.Code, rec.Body)
	}
}

func TestAToolRequestThatCannotBeBuiltFailsLikeAnUnreachableFunction(t *testing.T) {
	a := &appMCP{toolHTTP: &http.Client{}}
	if _, err := a.sendToFunction(context.Background(), "http://bad host/\x7f", toolCall{}); err == nil {
		t.Error("a request was built for a target that is not a URL")
	}
}

func TestAHookRefusalThatIsNotJSONIsPassedAsText(t *testing.T) {
	if got := hookBody([]byte("plain words")); got != "plain words" {
		t.Errorf("got %v", got)
	}
}

func TestABulkTableTakesTheRequestsSchemaWhenTheModelNamesNone(t *testing.T) {
	if got := bulkTable(proxy.AppMCPModel{Table: "t"}, "tenant_schema"); got.Schema != "tenant_schema" {
		t.Errorf("schema = %q", got.Schema)
	}
}

// A bulk call that cannot be minted for, and one whose body is not JSON or whose upsert key is not a
// writable field, are refused before any SQL.
func TestBulkRefusesTheCallsThatCannotBeMintedForOrReadOrKeyed(t *testing.T) {
	a := bulkRig(t, txwrite.New(txwrite.Config{Pool: noSQLPool{t}}))
	token := signApp(t, appClaims(withScope("mcp:read mcp:write"), func(c jwt.MapClaims) { c["role"] = "service_role" }))
	rec := a.do(http.MethodPost, "/app-mcp/bulk/task", proven(token, testMCPKey, `{"records":[{"external_id":"a"}]}`))
	if rec.Code != http.StatusForbidden {
		t.Errorf("another role: %d %s, want 403", rec.Code, rec.Body)
	}

	good := signApp(t, appClaims(withScope("mcp:read mcp:write")))
	rec = a.do(http.MethodPost, "/app-mcp/bulk/task", func(req *http.Request) {
		proven(good, testMCPKey, `{"records":[{"external_id":"a"}]}`)(req)
		req.Header.Set("Content-Type", "text/plain")
	})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a body that is not JSON: %d %s, want 400", rec.Code, rec.Body)
	}

	m := bulkManifest("public")
	for i := range m.MCPApp.Models[0].Fields {
		if m.MCPApp.Models[0].Fields[i].Name == "external_id" {
			m.MCPApp.Models[0].Fields[i].Writable = false
		}
	}
	ro := newAppRigWith(t, m, withTx(txwrite.New(txwrite.Config{Pool: noSQLPool{t}})))
	rec = ro.do(http.MethodPost, "/app-mcp/bulk/task", proven(good, testMCPKey, `{"records":[{"external_id":"a"}]}`))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("an upsert key that is not writable: %d %s, want 400", rec.Code, rec.Body)
	}
}

// The executor is built over the data pool when the deployment has one, and is off without it.
func TestTheExecutorIsBuiltOverTheDataPoolWhenThereIsOne(t *testing.T) {
	cfg := &config.Config{DataDatabaseURL: "postgres://u:x@127.0.0.1:1/none", DataPoolMaxConns: 2}
	res, err := data.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Close() })
	d := &Deps{Config: cfg, Resources: res}
	if err := d.txExecutor().Available(); err != nil {
		t.Errorf("the path is off with a data pool: %v", err)
	}
	if err := (&Deps{Config: &config.Config{}}).txExecutor().Available(); err == nil {
		t.Error("the path is on without a data pool")
	}
}

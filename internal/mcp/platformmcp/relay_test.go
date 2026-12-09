package platformmcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/mcpproof"
)

const (
	verifyOK  = `{"allowed":true,"role":"admin","sub":"project-user-9","permissions":{"read":true,"write":true,"elevatedSql":true}}`
	modelsOK  = `{"posts":{"label":"Posts"}}`
	recordsOK = `[{"id":1}]`
)

// relayCall is one request the fake relay got.
type relayCall struct {
	method, uri, auth, proof, mode, prefer, contentType string
	body                                                string
}

// fakeRelay is the control plane's data relay: it answers by gateway path and records every request.
// A refusal is sent for a path in refuse, with the tenant header unless the refusal is made before a
// project is named.
type fakeRelay struct {
	mu     sync.Mutex
	calls  []relayCall
	refuse map[string]relayRefusalCase
	status map[string]string
	// answers replaces the body for a gateway path with the given suffix.
	answers map[string]string
	srv     *httptest.Server
}

type relayRefusalCase struct {
	status     int
	body       string
	withTenant bool
}

func newFakeRelay(t *testing.T) *fakeRelay {
	t.Helper()
	f := &fakeRelay{refuse: map[string]relayRefusalCase{}, status: map[string]string{}, answers: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRelay) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, relayCall{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get(mcpproof.Header),
		r.Header.Get("X-Supatype-Acting-Mode"), r.Header.Get("Prefer"), r.Header.Get("Content-Type"), string(body)})
	refusal, refused := f.refuse[r.URL.Path[max(0, strings.LastIndex(r.URL.Path, "/studio")):]]
	f.mu.Unlock()
	w.Header().Set(SubjectHeader, relaySubject(r.Header.Get("Authorization")))
	if refused {
		if refusal.withTenant {
			w.Header().Set(TenantHeader, tenantOf(r.URL.Path))
		}
		w.WriteHeader(refusal.status)
		_, _ = w.Write([]byte(refusal.body))
		return
	}
	w.Header().Set(TenantHeader, tenantOf(r.URL.Path))
	w.Header().Set("Content-Range", "0-0/42")
	_, _ = w.Write([]byte(f.answerFor(r.URL.Path)))
}

// tenantOf is the tenant a path names, as the control plane's envTenantId does.
func tenantOf(path string) string {
	parts := strings.Split(strings.TrimPrefix(path, dataRoutes+"/"), "/")
	if parts[1] == "production" {
		return parts[0]
	}
	return parts[0] + "-" + parts[1]
}

func (f *fakeRelay) answerFor(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for suffix, body := range f.answers {
		if strings.HasSuffix(path, suffix) {
			return body
		}
	}
	switch {
	case strings.HasSuffix(path, "/studio/auth/verify"):
		return verifyOK
	case strings.HasSuffix(path, "/studio/models"):
		return modelsOK
	}
	return recordsOK
}

func (f *fakeRelay) refusing(path string, status int, code string, withTenant bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse[path] = relayRefusalCase{status: status, body: `{"error":"` + code + `"}`, withTenant: withTenant}
}

func (f *fakeRelay) requests() []relayCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]relayCall(nil), f.calls...)
}

// usageRecorder keeps what was counted.
type usageRecorder struct {
	mu     sync.Mutex
	counts []usageSeen
}

type usageSeen struct {
	tenant  mcpserver.Tenant
	surface mcpserver.Surface
}

func (u *usageRecorder) CountSurface(t mcpserver.Tenant, s mcpserver.Surface) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.counts = append(u.counts, usageSeen{t, s})
}

func (u *usageRecorder) all() []usageSeen {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]usageSeen(nil), u.counts...)
}

type dataRig struct {
	relay *fakeRelay
	audit *recordingAuditor
	usage *usageRecorder
	srv   *httptest.Server
}

func newDataRig(t *testing.T, maxPerProject int) *dataRig {
	t.Helper()
	relay, aud, usage := newFakeRelay(t), &recordingAuditor{}, &usageRecorder{}
	h, err := Handler(Deps{
		Resource: testResource, Issuer: testIssuer, ControlPlaneURL: relay.srv.URL, ProofKey: testKey,
		Audit: aud, MaxCallsPerProject: maxPerProject, Usage: usage,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &dataRig{relay: relay, audit: aud, usage: usage, srv: srv}
}

func (r *dataRig) connect(t *testing.T, token string) *sdk.ClientSession {
	t.Helper()
	return (&rig{srv: r.srv}).connect(t, token)
}

func writeClaims() map[string]any { return with(claims(), "scope", "mcp:read mcp:write org:o1") }

func TestRelaySendsTheProofBoundToTheTokenAndTheTarget(t *testing.T) {
	r := newDataRig(t, 0)
	token := mint(t, claims())
	res := callTool(t, r.connect(t, token), "list_records", map[string]any{"project": "shop", "model": "posts", "limit": 5})
	if res.IsError {
		t.Fatalf("list_records: %s", textOf(res))
	}
	got := r.relay.requests()
	if len(got) != 3 {
		t.Fatalf("%d relay calls, want verify, models and the data call: %+v", len(got), got)
	}
	for _, c := range got {
		if c.auth != "Bearer "+token || c.method != http.MethodGet || !strings.HasPrefix(c.uri, "/internal/mcp/data/shop/production/studio/") {
			t.Errorf("call %+v: want the caller's token, GET and the production route of shop", c)
		}
		call := mcpproof.Call{Method: c.method, Target: c.uri, Tenant: "platform", Token: token}
		if !mcpproof.Verify(testKey, c.proof, call, time.Now()) {
			t.Errorf("proof does not verify for %s", c.uri)
		}
		other := call
		other.Target += "x"
		if mcpproof.Verify(testKey, c.proof, other, time.Now()) {
			t.Errorf("proof verifies for another target than %s", c.uri)
		}
	}
	data := got[2]
	if !strings.HasPrefix(data.uri, "/internal/mcp/data/shop/production/studio/proxy/rest/v1/posts?") || data.prefer != "count=exact" || data.mode != "studio" {
		t.Errorf("data call %+v: want the Studio proxy table route, Prefer and the studio mode", data)
	}
}

func TestACallWithoutAProjectIsRefusedBeforeAnyCall(t *testing.T) {
	r := newDataRig(t, 0)
	cs := r.connect(t, mint(t, claims()))
	for _, args := range []map[string]any{{"model": "posts"}, {"project": "  ", "model": "posts"}} {
		res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "list_records", Arguments: args})
		if err == nil && !res.IsError {
			t.Fatalf("args %v were accepted", args)
		}
	}
	if n := len(r.relay.requests()); n != 0 {
		t.Errorf("%d relay calls, want none", n)
	}
	if n := len(r.usage.all()); n != 0 {
		t.Errorf("%d calls counted, want none", n)
	}
}

func TestTheTenantHeaderDrivesTheUsageCountAndTheAuditTenant(t *testing.T) {
	r := newDataRig(t, 0)
	cs := r.connect(t, mint(t, claims()))
	if res := callTool(t, cs, "list_models", map[string]any{"project": "shop", "environment": "staging"}); res.IsError {
		t.Fatalf("list_models: %s", textOf(res))
	}
	if got := r.usage.all(); len(got) != 1 || got[0] != (usageSeen{"shop-staging", mcpserver.SurfacePlatform}) {
		t.Fatalf("counted %+v, want one platform call for shop-staging, the tenant the control plane named", got)
	}
	e := r.audit.all()
	if len(e) != 1 || e[0].Tenant != "shop-staging" || e[0].Surface != mcpserver.SurfacePlatform || e[0].ActingMode != "studio" || e[0].Sub != testSub || e[0].Tool != "list_models" || e[0].Result != mcpserver.ResultOK {
		t.Fatalf("audit %+v, want tenant shop-staging, surface platform, studio mode, the verified subject", e)
	}
}

func TestACallRefusedBeforeATenantWasVerifiedCountsNothing(t *testing.T) {
	for code, status := range map[string]int{"not_found": 404, "not_granted": 403, "ambiguous_project": 409} {
		t.Run(code, func(t *testing.T) {
			r := newDataRig(t, 0)
			r.relay.refusing("/studio/auth/verify", status, code, false)
			res := callTool(t, r.connect(t, mint(t, claims())), "list_models", map[string]any{"project": "ghost"})
			if !res.IsError {
				t.Fatal("want a tool error")
			}
			if n := len(r.usage.all()); n != 0 {
				t.Errorf("counted %d calls, want none", n)
			}
			if e := r.audit.all(); len(e) != 1 || e[0].Tenant != "" || e[0].Result != mcpserver.ResultDenied || e[0].Surface != mcpserver.SurfacePlatform {
				t.Errorf("audit %+v, want one denied platform line with no tenant", e)
			}
		})
	}
}

// The control plane names the tenant only for a call it relayed, and the MCP counts a call only for a
// tenant the control plane named, so a refusal it makes first bills nobody: a member with no Studio
// access cannot run up the organisation's API requests.
func TestARefusalTheControlPlaneMakesBeforeRelayingIsAToolErrorAndCountsNothing(t *testing.T) {
	cases := map[string]struct {
		status int
		want   string
	}{
		"read_only":              {403, "read access only"},
		"no_studio_role":         {403, "no Studio role"},
		"cannot_elevate":         {403, "elevated"},
		"project_paused":         {409, "paused"},
		"project_unavailable":    {503, "cannot serve requests"},
		"identity_link_required": {403, "has not linked their account"},
		"invalid_acting_mode":    {400, "acting mode"},
		"route_not_allowed":      {400, "may not make that call"},
	}
	for code, c := range cases {
		t.Run(code, func(t *testing.T) {
			r := newDataRig(t, 0)
			r.relay.refusing("/studio/auth/verify", c.status, code, false)
			res := callTool(t, r.connect(t, mint(t, claims())), "list_models", map[string]any{"project": "shop"})
			if !res.IsError || !strings.Contains(textOf(res), c.want) {
				t.Fatalf("result %q, want a tool error containing %q", textOf(res), c.want)
			}
			if n := len(r.usage.all()); n != 0 {
				t.Errorf("counted %d calls, want none: the control plane named no tenant", n)
			}
			if e := r.audit.all(); len(e) != 1 || e[0].Tenant != "" || e[0].Result != mcpserver.ResultDenied || e[0].Surface != mcpserver.SurfacePlatform {
				t.Errorf("audit %+v, want one denied platform line with no tenant", e)
			}
		})
	}
}

// A refusal that comes with a tenant is a call the control plane relayed (the gateway was down, say):
// it is counted for that tenant, as the project MCP counts a refusal after the gateway named the project.
func TestARefusalThatNamesATenantIsCountedForIt(t *testing.T) {
	r := newDataRig(t, 0)
	r.relay.refusing("/studio/auth/verify", 503, "project_unavailable", true)
	res := callTool(t, r.connect(t, mint(t, claims())), "list_models", map[string]any{"project": "shop"})
	if !res.IsError || !strings.Contains(textOf(res), "cannot serve requests") {
		t.Fatalf("result %q", textOf(res))
	}
	if got := r.usage.all(); len(got) != 1 || got[0].tenant != "shop" {
		t.Errorf("counted %+v, want one call for shop: the control plane named it", got)
	}
	if e := r.audit.all(); len(e) != 1 || e[0].Tenant != "shop" || e[0].Result != mcpserver.ResultDenied || e[0].Sub != testSub {
		t.Errorf("audit %+v, want one denied line for shop", e)
	}
}

func TestARefusalOnTheDataCallIsAToolErrorToo(t *testing.T) {
	r := newDataRig(t, 0)
	r.relay.refusing("/studio/proxy/rest/v1/posts", 403, "no_studio_role", true)
	res := callTool(t, r.connect(t, mint(t, claims())), "list_records", map[string]any{"project": "shop", "model": "posts"})
	if !res.IsError || !strings.Contains(textOf(res), "no Studio role") {
		t.Fatalf("result %q", textOf(res))
	}
	if e := r.audit.all(); len(e) != 1 || e[0].Result != mcpserver.ResultError || e[0].Tenant != "shop" {
		t.Errorf("audit %+v", e)
	}
}

func TestA401FromTheRelayIsTheClientsChallenge(t *testing.T) {
	for _, path := range []string{"/studio/auth/verify", "/studio/models"} {
		t.Run(path, func(t *testing.T) {
			r := newDataRig(t, 0)
			r.relay.refusing(path, 401, "invalid_token", false)
			call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_models","arguments":{"project":"shop"}}}`
			resp := (&rig{srv: r.srv}).post(t, authHeader(mint(t, claims())), call)
			got := resp.Header.Get("WWW-Authenticate")
			if resp.StatusCode != 401 || !strings.Contains(got, "resource_metadata=") {
				t.Errorf("status %d challenge %q, want 401 with the challenge", resp.StatusCode, got)
			}
			if n := len(r.usage.all()); path == "/studio/auth/verify" && n != 0 {
				t.Errorf("counted %d calls for a refused token", n)
			}
		})
	}
}

func TestTheRelayForwardsTheBodyAndOnlyTheAllowedHeaders(t *testing.T) {
	r := newDataRig(t, 0)
	up := relayUpstream{cp: controlPlane{base: r.relay.srv.URL, key: testKey, http: http.DefaultClient, clock: time.Now}}
	_, err := up.Do(context.Background(), mcpserver.UpstreamRequest{
		Gateway: relayPath("shop", "production"), Token: "tok", Method: http.MethodPost, Path: "/studio/proxy/rest/v1/rpc/publish",
		Body: []byte(`{"a":1}`), ActingMode: "elevated",
		Header: http.Header{"Prefer": {"return=representation"}, "Cookie": {"x=1"}, "X-Evil": {"1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := r.relay.requests()[0]
	if c.body != `{"a":1}` || c.method != http.MethodPost || c.prefer != "return=representation" || c.mode != "elevated" || c.contentType != "application/json" {
		t.Errorf("call %+v, want the method, body, Prefer, mode and content type carried on", c)
	}
	call := mcpproof.Call{Method: c.method, Target: c.uri, Tenant: "platform", Token: "tok", Body: []byte(c.body)}
	if !mcpproof.Verify(testKey, c.proof, call, time.Now()) {
		t.Errorf("the proof does not cover the body the control plane receives")
	}
}

func TestAReadOnlyScopeDoesNotListTheWriteTools(t *testing.T) {
	r := newDataRig(t, 0)
	names := func(token string) map[string]*sdk.Tool {
		listed, err := r.connect(t, token).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]*sdk.Tool{}
		for _, tool := range listed.Tools {
			out[tool.Name] = tool
		}
		return out
	}
	readOnly := names(mint(t, claims()))
	if len(readOnly) != 8 {
		t.Errorf("read scope lists %d tools, want the 3 account tools and the 5 read tools", len(readOnly))
	}
	for _, w := range []string{"create_record", "update_record", "delete_record", "save_draft", "publish", "unpublish", "preview_link"} {
		if readOnly[w] != nil {
			t.Errorf("read scope lists %s", w)
		}
	}
	if all := names(mint(t, writeClaims())); len(all) != 15 || all["create_record"] == nil {
		t.Errorf("write scope lists %d tools, want all 15", len(all))
	}
	if opaque := names("spt_" + strings.Repeat("a", 40)); len(opaque) != 15 {
		t.Errorf("an opaque token lists %d tools, want all 15: its scope is the control plane's to judge", len(opaque))
	}
}

func TestTitlesAndHintsMatchTheSpecTable(t *testing.T) {
	r := newDataRig(t, 0)
	listed, err := r.connect(t, mint(t, claims())).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"list_models": "List models", "describe_model": "Describe a model", "list_records": "List records", "get_record": "Get a record", "list_versions": "List versions"}
	for _, tool := range listed.Tools {
		title, ok := want[tool.Name]
		if !ok {
			continue
		}
		a := tool.Annotations
		if tool.Title != title || a == nil || a.Title != title || !a.ReadOnlyHint {
			t.Errorf("%s: title %q annotations %+v, want %q and read-only", tool.Name, tool.Title, a, title)
		}
		delete(want, tool.Name)
	}
	if len(want) != 0 {
		t.Errorf("not listed: %v", want)
	}
}

func TestEveryDataToolTakesAProject(t *testing.T) {
	r := newDataRig(t, 0)
	listed, _ := r.connect(t, mint(t, claims())).ListTools(context.Background(), nil)
	for _, tool := range listed.Tools {
		raw, _ := json.Marshal(tool.InputSchema)
		isData := !strings.HasPrefix(tool.Name, "list_organizations") && tool.Name != "list_projects" && tool.Name != "get_project"
		if isData && !strings.Contains(string(raw), `"environment"`) {
			t.Errorf("%s takes no environment: %s", tool.Name, raw)
		}
	}
}

func TestTheProjectCapIsPerTenantAndOnlyInFlightCallsHoldIt(t *testing.T) {
	r := newDataRig(t, 1)
	gate, reached := make(chan struct{}), make(chan struct{}, 4)
	var release sync.Once
	open := func() { release.Do(func() { close(gate) }) }
	t.Cleanup(open)
	r.relay.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/studio/models") && strings.Contains(req.URL.Path, "/slow/") {
			reached <- struct{}{}
			<-gate
		}
		r.relay.serve(w, req)
	})
	cs := r.connect(t, mint(t, claims()))
	done := make(chan *sdk.CallToolResult, 1)
	go func() {
		res, _ := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "list_models", Arguments: map[string]any{"project": "slow"}})
		done <- res
	}()
	<-reached
	res := callTool(t, r.connect(t, mint(t, claims())), "list_models", map[string]any{"project": "slow"})
	if !res.IsError || !strings.Contains(textOf(res), "too many tool calls in flight") {
		t.Errorf("second call on the same project: %q, want it turned away", textOf(res))
	}
	if res := callTool(t, r.connect(t, mint(t, claims())), "list_models", map[string]any{"project": "other"}); res.IsError {
		t.Errorf("another project is held by the first: %s", textOf(res))
	}
	open()
	if first := <-done; first == nil || first.IsError {
		t.Errorf("the first call: %+v", first)
	}
}

func TestAnUnreachableControlPlaneIsTheGatewayUnreachableError(t *testing.T) {
	r := newDataRig(t, 0)
	cs := r.connect(t, mint(t, claims()))
	r.relay.srv.Close()
	res := callTool(t, cs, "list_models", map[string]any{"project": "shop"})
	if !res.IsError || !strings.Contains(textOf(res), mcpserver.ErrGatewayUnreachable.Error()) {
		t.Fatalf("result %q, want the unreachable message and no address", textOf(res))
	}
	if n := len(r.usage.all()); n != 0 {
		t.Errorf("counted %d calls, want none: no tenant was verified", n)
	}
	if err := relayDown(mcpserver.ErrResponseTooLarge); err != mcpserver.ErrResponseTooLarge {
		t.Errorf("relayDown(too large) = %v, want it kept", err)
	}
}

// verifyNamingTheToken is a verify answer whose own subject is the token's, so the gateway's answer
// alone would pass the verifier's subject check: only the control plane's subject header can refuse it.
const verifyNamingTheToken = `{"allowed":true,"role":"admin","sub":"` + testSub + `","permissions":{"read":true,"write":true,"elevatedSql":true}}`

type verifyAnswer struct {
	headers map[string]string
	body    string
}

func TestAVerifyAnswerThatDoesNotNameTheProjectOrThePersonIsRefusedUncounted(t *testing.T) {
	answer := func(a verifyAnswer) *dataRig {
		r := newDataRig(t, 0)
		r.relay.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			for k, v := range a.headers {
				w.Header().Set(k, v)
			}
			_, _ = w.Write([]byte(a.body))
		})
		return r
	}
	for label, a := range map[string]verifyAnswer{
		"no tenant":       {map[string]string{SubjectHeader: testSub}, verifyOK},
		"no subject":      {map[string]string{TenantHeader: "shop"}, verifyOK},
		"another subject": {map[string]string{TenantHeader: "shop", SubjectHeader: "someone-else"}, verifyOK},
		"another subject, the gateway naming the token's": {
			map[string]string{TenantHeader: "shop", SubjectHeader: "someone-else"}, verifyNamingTheToken,
		},
	} {
		t.Run(label, func(t *testing.T) {
			r := answer(a)
			res := callTool(t, r.connect(t, mint(t, claims())), "list_models", map[string]any{"project": "shop"})
			if !res.IsError {
				t.Fatalf("want a tool error, got %q", textOf(res))
			}
			if n := len(r.usage.all()); n != 0 {
				t.Errorf("counted %d calls, want none", n)
			}
		})
	}
}

func TestAnAnswerThatIsNotARelayRefusalIsTheGatewaysOwn(t *testing.T) {
	r := newDataRig(t, 0)
	r.relay.refusing("/studio/auth/verify", 500, "boom", true)
	res := callTool(t, r.connect(t, mint(t, claims())), "list_models", map[string]any{"project": "shop"})
	if !res.IsError || !strings.Contains(textOf(res), "answered 500") {
		t.Fatalf("result %q, want the verifier's own unavailable error", textOf(res))
	}
}

func TestArgumentsAreReadAndDefaulted(t *testing.T) {
	req := func(raw string) *sdk.CallToolRequest {
		return &sdk.CallToolRequest{Params: &sdk.CallToolParamsRaw{Arguments: json.RawMessage(raw)}}
	}
	if a, err := argsOf(req(`{"project":" shop "}`)); err != nil || a.Project != "shop" || a.Environment != "production" {
		t.Errorf("args %+v, err %v: want shop and the production default", a, err)
	}
	if a, err := argsOf(req(`{"project":"shop","environment":" staging "}`)); err != nil || a.Environment != "staging" {
		t.Errorf("args %+v, err %v", a, err)
	}
	for _, bad := range []string{`[]`, `{}`, ``} {
		if _, err := argsOf(req(bad)); err == nil {
			t.Errorf("arguments %q were accepted", bad)
		}
	}
	if _, err := argsOf(&sdk.CallToolRequest{}); err == nil {
		t.Error("a request with no parameters was accepted")
	}
}

func TestACallWithNoVerifiedIdentityResolvesNoCaller(t *testing.T) {
	_, err := callerResolver(relayUpstream{})(context.Background(), &sdk.CallToolRequest{})
	if err == nil || !strings.Contains(err.Error(), "no verified identity") {
		t.Errorf("err = %v", err)
	}
}

func TestWithSubKeepsAnAnswerItCannotReadAndSetsTheRest(t *testing.T) {
	if got := withSub([]byte("not json"), "x"); string(got) != "not json" {
		t.Errorf("got %q", got)
	}
	var fields map[string]any
	if err := json.Unmarshal(withSub([]byte(verifyOK), "u"), &fields); err != nil || fields["sub"] != "u" || fields["role"] != "admin" {
		t.Errorf("fields %v, err %v", fields, err)
	}
}

func TestA401WithNoCallToTellIsStillTheTokenRefusal(t *testing.T) {
	if err := relayRefusal(context.Background(), answer{status: http.StatusUnauthorized}); err != ErrTokenRefused {
		t.Errorf("err = %v", err)
	}
	if got := orElse("", "b"); got != "b" {
		t.Errorf("orElse = %q", got)
	}
}

func TestAProjectOrEnvironmentThatIsNotAPlainIdentifierIsRefusedBeforeAnyCall(t *testing.T) {
	r := newDataRig(t, 0)
	cs := r.connect(t, mint(t, claims()))
	bad := []string{".", "..", "a/b", `a\b`, "%2e%2e", "a%2fb", "a\x00b", "a\nb", "a b", "a.b", "../x"}
	var cases []map[string]any
	for _, v := range bad {
		cases = append(cases, map[string]any{"project": v, "model": "posts"}, map[string]any{"project": "shop", "environment": v, "model": "posts"})
	}
	for _, args := range cases {
		res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "list_records", Arguments: args})
		if err != nil || !res.IsError || !strings.Contains(textOf(res), "letters, digits, dash and underscore") {
			t.Errorf("args %q: err %v, result %q, want a refusal that names the allowed characters", args, err, textOf(res))
		}
	}
	if n := len(r.relay.requests()); n != 0 {
		t.Errorf("%d relay calls, want none", n)
	}
	if n := len(r.usage.all()); n != 0 {
		t.Errorf("%d calls counted, want none", n)
	}
}

func TestRealRefsSlugsAndEnvironmentNamesAreAccepted(t *testing.T) {
	req := func(project, env string) *sdk.CallToolRequest {
		raw, _ := json.Marshal(map[string]string{"project": project, "environment": env})
		return &sdk.CallToolRequest{Params: &sdk.CallToolParamsRaw{Arguments: raw}}
	}
	for _, p := range []string{"st8k2m4xq9", "my-shop-1a2b3c4d", "-1a2b3c4d", "Shop_1"} {
		for _, e := range []string{"production", "staging", "preview", "feature-1"} {
			if _, err := argsOf(req(p, e)); err != nil {
				t.Errorf("project %q environment %q refused: %v", p, e, err)
			}
		}
	}
}

// relaySubject is the subject the control plane verifies a token as: a JWT's own, and the signed-in
// user for an opaque spt_ token, whose claims the MCP cannot read.
func relaySubject(authorization string) string {
	if strings.HasPrefix(strings.TrimPrefix(authorization, "Bearer "), "spt_") {
		return testSub
	}
	return subOf(authorization)
}

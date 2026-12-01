package gateway

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/proxy"
)

// restCall is one call the MCP makes to /rest/v1 for a signed-in end user.
type restCall struct {
	method string
	target string
	body   string
	scope  string // empty means the default of both scopes
	header map[string]string
}

func (c restCall) send(t *testing.T, a *appRig, token string) (int, http.Header, map[string]any) {
	t.Helper()
	rec := a.do(c.method, c.target, func(req *http.Request) {
		proven(token, testMCPKey, c.body)(req)
		for k, v := range c.header {
			req.Header.Set(k, v)
		}
	})
	return rec.Code, rec.Header(), bodyOf(rec.Body.Bytes())
}

func (c restCall) token(t *testing.T) string {
	if c.scope == "" {
		return signApp(t, appClaims())
	}
	return signApp(t, appClaims(withScope(c.scope)))
}

func (c restCall) with(mutate func(*restCall)) restCall {
	mutate(&c)
	return c
}

type refusal struct {
	name   string
	call   restCall
	status int
	code   string
	column string
}

func TestTheGatewayRefusesWhatTheDeveloperDidNotExpose(t *testing.T) {
	get := func(target string) restCall { return restCall{method: http.MethodGet, target: target} }
	post := func(target, body string) restCall {
		return restCall{method: http.MethodPost, target: target, body: body}
	}
	patch := func(target, body string) restCall {
		return restCall{method: http.MethodPatch, target: target, body: body}
	}
	refusals := []refusal{
		{"a table that is not exposed", get("/rest/v1/secrets"), 403, "not_exposed", ""},
		{"the API root", get("/rest/v1/"), 403, "not_exposed", ""},
		{"a path below a table", get("/rest/v1/task/extra"), 403, "not_exposed", ""},
		{"rpc by GET", get("/rest/v1/rpc/do_it"), 403, "not_exposed", ""},
		{"rpc by POST", post("/rest/v1/rpc/do_it", `{}`), 403, "not_exposed", ""},
		{"rpc on an exposed table's name", post("/rest/v1/rpc/task", `{}`), 403, "not_exposed", ""},
		{"delete that is not exposed", restCall{method: http.MethodDelete, target: "/rest/v1/task?id=eq.1"}, 403, "not_exposed", ""},
		{"a write to a read-only model", post("/rest/v1/note", `{"body":"x"}`), 403, "not_exposed", ""},
		{"PUT", restCall{method: http.MethodPut, target: "/rest/v1/task?id=eq.1", body: `{"title":"x"}`}, 403, "not_exposed", ""},
		{"an upsert by Prefer", post("/rest/v1/task", `{"title":"x"}`).with(func(c *restCall) {
			c.header = map[string]string{"Prefer": "resolution=merge-duplicates"}
		}), 400, "not_exposed", ""},
		{"an upsert hidden in a Prefer list", post("/rest/v1/task", `{"title":"x"}`).with(func(c *restCall) {
			c.header = map[string]string{"Prefer": "return=representation, Resolution=ignore-duplicates"}
		}), 400, "not_exposed", ""},
		{"an upsert by on_conflict", post("/rest/v1/task?on_conflict=id", `{"title":"x"}`), 400, "not_exposed", ""},
		{"an embedded select", get("/rest/v1/task?select=id,owner(name)"), 400, "not_exposed", "owner(name)"},
		{"select star", get("/rest/v1/task?select=*"), 400, "not_exposed", "*"},
		{"select star beside a column", get("/rest/v1/task?select=id,*"), 400, "not_exposed", "*"},
		{"an unexposed column in select", get("/rest/v1/task?select=id,internal_score"), 400, "not_exposed", "internal_score"},
		{"an unexposed column behind an alias", get("/rest/v1/task?select=x:internal_score"), 400, "not_exposed", "x:internal_score"},
		{"an unexposed column behind a cast", get("/rest/v1/task?select=internal_score::text"), 400, "not_exposed", "internal_score::text"},
		{"an unexposed column behind a JSON path", get("/rest/v1/task?select=internal_score->a"), 400, "not_exposed", "internal_score->a"},
		{"an unexposed column in a filter", get("/rest/v1/task?internal_score=gt.5"), 400, "not_exposed", "internal_score"},
		{"an unexposed column inside or", get("/rest/v1/task?or=" + url.QueryEscape(`(title.eq."a",internal_score.gt."1")`)), 400, "not_exposed", "internal_score"},
		{"an unexposed column nested in and, not and or", get("/rest/v1/task?and=" + url.QueryEscape(`(title.eq."a",not.or(internal_score.eq."1",status.eq."x"))`)), 400, "not_exposed", "not"},
		{"a filter on an embedded resource", get("/rest/v1/task?owner.name=eq.x"), 400, "not_exposed", "owner.name"},
		{"an unexposed column in order", get("/rest/v1/task?order=internal_score.desc"), 400, "not_exposed", "internal_score"},
		{"exploit: unbalanced paren in or", get("/rest/v1/task?or=(title.eq.(,internal_score.eq.1)"), 400, "not_exposed", "title.eq value"},
		{"exploit: escaped quote in and", get(`/rest/v1/task?and=(data->"a\"".eq.1,internal_score.like.a*)`), 400, "not_exposed", `data->"a\"".eq.1`},
		{"exploit: escaped quote in select", get(`/rest/v1/task?select=data->"a\"",internal_score`), 400, "not_exposed", `data->"a\""`},
		{"exploit: escaped quote in order", get(`/rest/v1/task?order=data->"a\"",internal_score.desc`), 400, "not_exposed", `data->"a\""`},
		{"an unexposed column in a keyset or", get("/rest/v1/task?or=" + url.QueryEscape(`(title.gt."a",and(title.eq."a",internal_score.gt."1"))`)), 400, "not_exposed", "internal_score"},
		{"an operator off the list in or", get("/rest/v1/task?or=(title.fts.a)"), 400, "not_exposed", "title.fts.a"},
		{"a hostile value left unquoted", get("/rest/v1/task?or=" + url.QueryEscape(`(title.gt.x),internal_score.eq.1,and(id.eq.1)`)), 400, "not_exposed", ""},
		{"a quote closed early by a hostile value", get("/rest/v1/task?or=" + url.QueryEscape(`(title.gt."x"),internal_score.eq.1,and(id.eq."1")`)), 400, "not_exposed", ""},
		{"logic nested three deep", get("/rest/v1/task?or=(and(or(id.eq.1)))"), 400, "not_exposed", "(nested too deep)"},
		{"a second or that is not exposed", get("/rest/v1/task?or=" + url.QueryEscape(`(id.eq."1")`) + "&or=" + url.QueryEscape(`(internal_score.eq."1")`)), 400, "not_exposed", "internal_score"},
		{"a negated logic tree", get("/rest/v1/task?not.or=(title.eq.x)"), 400, "invalid_query", ""},
		{"a quote in a filter key", get(`/rest/v1/task?data->"a"=eq.1`), 400, "not_exposed", `data->"a"`},
		{"an update with no filter", patch("/rest/v1/task", `{"status":"done"}`), 400, "invalid_query", ""},
		{"an update filtered by something other than the key", patch("/rest/v1/task?status=eq.open", `{"status":"done"}`), 400, "invalid_query", ""},
		{"an update keyed by a range", patch("/rest/v1/task?id=gt.0", `{"status":"done"}`), 400, "invalid_query", ""},
		{"an update keyed twice", patch("/rest/v1/task?id=eq.1&id=eq.2", `{"status":"done"}`), 400, "invalid_query", ""},
		{"an update keyed by an empty value", patch("/rest/v1/task?id=eq.", `{"status":"done"}`), 400, "invalid_query", ""},
		{"a backslash in order", get(`/rest/v1/task?order=title\,internal_score`), 400, "not_exposed", `title\`},
		{"an unknown order modifier", get("/rest/v1/task?order=title.sideways"), 400, "not_exposed", "title.sideways"},
		{"an unexposed column in a create body", post("/rest/v1/task", `{"title":"x","owner_id":"u2"}`), 400, "not_exposed", "owner_id"},
		{"an unexposed column in one row of a bulk body", post("/rest/v1/task", `[{"title":"x"},{"title":"y","internal_score":1}]`), 400, "not_exposed", "internal_score"},
		{"a column the model does not let the caller write", post("/rest/v1/task", `{"title":"x","id":"abc"}`), 400, "not_exposed", "id"},
		{"an unexposed column in an update body", patch("/rest/v1/task?id=eq.1", `{"internal_score":1}`), 400, "not_exposed", "internal_score"},
		{"an unexposed column in columns", post("/rest/v1/task?columns=title,internal_score", `{"title":"x"}`), 400, "not_exposed", "internal_score"},
		{"a body that is not JSON", post("/rest/v1/task", `title,x`), 400, "invalid_body", ""},
		{"a body that is not an object", post("/rest/v1/task", `[1]`), 400, "invalid_body", ""},
		{"an empty create", post("/rest/v1/task", ``), 400, "invalid_body", ""},
		{"another schema by profile", get("/rest/v1/task?select=id").with(func(c *restCall) {
			c.header = map[string]string{"Accept-Profile": "private"}
		}), 400, "not_exposed", ""},
		{"a query plan", get("/rest/v1/task?select=id").with(func(c *restCall) {
			c.header = map[string]string{"Accept": "application/vnd.pgrst.plan+json"}
		}), 400, "not_exposed", ""},
	}
	for _, r := range refusals {
		a := newAppRig(t, appManifest())
		code, _, body := r.call.send(t, a, r.call.token(t))
		if code != r.status || body["error"] != r.code {
			t.Errorf("%s: status %d %v, want %d %s", r.name, code, body, r.status, r.code)
		}
		if r.column != "" && body["column"] != r.column {
			t.Errorf("%s: column %v, want %q", r.name, body["column"], r.column)
		}
		if got, ok := a.lastHit(); ok {
			t.Errorf("%s: reached %s", r.name, got.upstream)
		}
	}
}

// The runtime switch only narrows: an operation or a whole model it names is refused.
func TestTheGatewayHonoursTheRuntimeSwitch(t *testing.T) {
	cases := map[string]struct {
		disabled map[string]proxy.DisabledOps
		call     restCall
	}{
		"create off":  {map[string]proxy.DisabledOps{"Task": {Operations: []string{"create"}}}, restCall{method: http.MethodPost, target: "/rest/v1/task", body: `{"title":"x"}`}},
		"model off":   {map[string]proxy.DisabledOps{"Task": {All: true}}, restCall{method: http.MethodGet, target: "/rest/v1/task?select=id"}},
		"project off": {map[string]proxy.DisabledOps{"*": {All: true}}, restCall{method: http.MethodGet, target: "/rest/v1/note?select=id"}},
	}
	for name, c := range cases {
		m := appManifest()
		m.MCPApp.DisabledOperations = c.disabled
		a := newAppRig(t, m)
		code, _, body := c.call.send(t, a, c.call.token(t))
		if code != http.StatusForbidden || body["error"] != "not_exposed" {
			t.Errorf("%s: status %d %v, want 403 not_exposed", name, code, body)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", name)
		}
	}
}

// A write with a token that holds only mcp:read, or none, is refused with the step-up challenge.
func TestAWriteNeedsTheWriteScope(t *testing.T) {
	for _, scope := range []string{"mcp:read", "none-of-ours"} {
		for _, method := range []string{http.MethodPost, http.MethodPatch} {
			a := newAppRig(t, appManifest())
			target := "/rest/v1/task"
			if method == http.MethodPatch {
				target += "?id=eq.1"
			}
			c := restCall{method: method, target: target, body: `{"title":"x"}`, scope: scope}
			code, header, body := c.send(t, a, c.token(t))
			if code != http.StatusForbidden {
				t.Errorf("%s %s: status %d %v, want 403", scope, method, code, body)
			}
			if got := header.Get("WWW-Authenticate"); got != `Bearer error="insufficient_scope", scope="mcp:write"` {
				t.Errorf("%s %s: WWW-Authenticate %q", scope, method, got)
			}
			if _, ok := a.lastHit(); ok {
				t.Errorf("%s %s: reached the data API", scope, method)
			}
		}
	}
	a := newAppRig(t, appManifest())
	noScope := signApp(t, appClaims(without("scope")))
	code, _, _ := restCall{method: http.MethodPost, target: "/rest/v1/task", body: `{"title":"x"}`}.send(t, a, noScope)
	if code != http.StatusForbidden {
		t.Errorf("no scope claim: status %d, want 403", code)
	}
}

// A read needs only mcp:read.
func TestAReadNeedsOnlyTheReadScope(t *testing.T) {
	a := newAppRig(t, appManifest())
	c := restCall{method: http.MethodGet, target: "/rest/v1/task?select=id", scope: "mcp:read"}
	if code, _, body := c.send(t, a, c.token(t)); code != http.StatusOK {
		t.Fatalf("status %d %v", code, body)
	}
}

func TestTheGatewayServesWhatIsExposed(t *testing.T) {
	cases := []struct {
		name string
		call restCall
		path string
	}{
		{"a filtered, ordered read", restCall{method: http.MethodGet, target: "/rest/v1/task?select=id,title&status=eq.open&order=created_at.desc.nullslast&limit=10&offset=0"}, "/task"},
		{"a list with a quoted comma", restCall{method: http.MethodGet, target: `/rest/v1/task?select=id&title=in.("a,b",c)`}, "/task"},
		{"a keyset page", restCall{method: http.MethodGet, target: "/rest/v1/task?select=id&order=created_at.asc.nullslast,id.asc&or=" + url.QueryEscape(`(created_at.gt."2026-01-01T00:00:00+00:00",and(created_at.eq."2026-01-01T00:00:00+00:00",id.gt."7"),created_at.is.null)`)}, "/task"},
		{"a keyset page with hostile values quoted", restCall{method: http.MethodGet, target: "/rest/v1/task?select=id&or=" + url.QueryEscape(`(title.gt."x\"),internal_score.eq.1,and(id.eq.\\",id.gt."a,b)")`)}, "/task"},
		{"a create", restCall{method: http.MethodPost, target: "/rest/v1/task", body: `{"title":"x","status":"open"}`, header: map[string]string{"Prefer": "return=representation"}}, "/task"},
		{"a bulk create", restCall{method: http.MethodPost, target: "/rest/v1/task", body: `[{"title":"x"},{"title":"y","due_on":"2026-01-01"}]`}, "/task"},
		{"an update", restCall{method: http.MethodPatch, target: "/rest/v1/task?id=eq.1", body: `{"status":"done"}`}, "/task"},
		{"a read-only model's read", restCall{method: http.MethodGet, target: "/rest/v1/note?select=id,body"}, "/note"},
	}
	for _, c := range cases {
		a := newAppRig(t, appManifest())
		code, _, body := c.call.send(t, a, c.call.token(t))
		got, ok := a.lastHit()
		if code != http.StatusOK || !ok || got.upstream != "postgrest" || got.path != c.path {
			t.Errorf("%s: status %d %v, reached %v %s", c.name, code, body, ok, got.path)
		}
	}
}

// A read with no select would return every column the table has, including unexposed ones, so the
// gateway names the exposed columns itself.
func TestTheGatewayNamesTheExposedColumnsWhenTheCallNamesNone(t *testing.T) {
	cases := map[string]restCall{
		"a read":                      {method: http.MethodGet, target: "/rest/v1/task?status=eq.open"},
		"a create returning the row":  {method: http.MethodPost, target: "/rest/v1/task", body: `{"title":"x"}`, header: map[string]string{"Prefer": "return=representation"}},
		"an update returning the row": {method: http.MethodPatch, target: "/rest/v1/task?id=eq.1", body: `{"status":"done"}`, header: map[string]string{"Prefer": "return=representation"}},
	}
	for name, c := range cases {
		a := newAppRig(t, appManifest())
		if code, _, body := c.send(t, a, c.token(t)); code != http.StatusOK {
			t.Fatalf("%s: status %d %v", name, code, body)
		}
		got, _ := a.lastHit()
		q, _ := url.ParseQuery(got.query)
		if q.Get("select") != "id,title,status,due_on,created_at" {
			t.Errorf("%s: select %q, want the exposed columns in schema order", name, q.Get("select"))
		}
		if strings.Contains(got.query, "internal") {
			t.Errorf("%s: query %q", name, got.query)
		}
	}
}

// What reaches PostgREST is a token the gateway minted from the caller's claims: the user audience,
// at most 60 seconds, the MCP marked on the call, and nothing of the original token.
func TestWhatReachesTheDataAPIIsAMintedUserToken(t *testing.T) {
	a := newAppRig(t, appManifest())
	original := signApp(t, appClaims(withClaim("supatype_studio", "write")))
	rec := a.do(http.MethodGet, "/rest/v1/task?select=id", func(req *http.Request) {
		req.Header.Set("apikey", "anon-key")
		proven(original, testMCPKey, "")(req)
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	got, _ := a.lastHit()
	auth := got.header.Get("Authorization")
	if strings.Contains(auth, original) || !strings.HasPrefix(auth, "Bearer ") {
		t.Fatalf("Authorization %q is not a minted token", auth)
	}
	claims := jwt.MapClaims{}
	if _, err := jwt.NewParser().ParseWithClaims(strings.TrimPrefix(auth, "Bearer "), claims, func(*jwt.Token) (any, error) {
		return []byte(testJWTSecret), nil
	}); err != nil {
		t.Fatalf("the minted token does not verify: %v", err)
	}
	if aud, _ := claims.GetAudience(); len(aud) != 1 || aud[0] != "authenticated" {
		t.Errorf("aud %v, want [authenticated]", aud)
	}
	exp, _ := claims.GetExpirationTime()
	iat, _ := claims.GetIssuedAt()
	if exp == nil || iat == nil || exp.Sub(iat.Time) > time.Minute || exp.Sub(iat.Time) <= 0 {
		t.Errorf("lifetime %v to %v, want at most 60s", iat, exp)
	}
	if claims["sub"] != "user-1" || claims["role"] != "authenticated" || claims["session_id"] != appSessionID || claims["client_id"] != "client-1" {
		t.Errorf("identity claims: %v", claims)
	}
	if _, ok := claims["app_metadata"]; !ok {
		t.Errorf("app_metadata dropped: %v", claims)
	}
	for _, claim := range []string{"scope", "supatype_studio"} {
		if _, ok := claims[claim]; ok {
			t.Errorf("claim %s carried upstream", claim)
		}
	}
	if got.header.Get("X-Supatype-Via") != "mcp" || got.header.Get("X-Supatype-Mcp-Client") != "client-1" {
		t.Errorf("via %q, client %q", got.header.Get("X-Supatype-Via"), got.header.Get("X-Supatype-Mcp-Client"))
	}
	if got.header.Get("apikey") == original || strings.Contains(got.header.Get("Apikey"), original) {
		t.Errorf("the original token travelled as apikey")
	}
	if got.header.Get(mcpproof.Header) != "" {
		t.Errorf("the proof travelled upstream")
	}
}

// The minted token never outlives the caller's own.
func TestTheMintedTokenNeverOutlivesTheCallers(t *testing.T) {
	a := newAppRig(t, appManifest())
	soon := time.Now().Add(20 * time.Second).Unix()
	c := restCall{method: http.MethodGet, target: "/rest/v1/task?select=id"}
	if code, _, body := c.send(t, a, signApp(t, appClaims(withClaim("exp", soon)))); code != http.StatusOK {
		t.Fatalf("status %d %v", code, body)
	}
	got, _ := a.lastHit()
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(strings.TrimPrefix(got.header.Get("Authorization"), "Bearer "), claims); err != nil {
		t.Fatal(err)
	}
	if exp, _ := claims.GetExpirationTime(); exp == nil || exp.Unix() > soon {
		t.Errorf("exp %v is after the caller's %d", exp, soon)
	}
}

// A client may not mark its own call as anything else: the headers are the gateway's to set.
func TestTheMCPMarkersAreTheGatewaysToSet(t *testing.T) {
	a := newAppRig(t, appManifest())
	c := restCall{method: http.MethodGet, target: "/rest/v1/task?select=id", header: map[string]string{
		"X-Supatype-Via": "app", "X-Supatype-Mcp-Client": "someone-else",
	}}
	c.send(t, a, c.token(t))
	got, _ := a.lastHit()
	if got.header.Get("X-Supatype-Via") != "mcp" || got.header.Get("X-Supatype-Mcp-Client") != "client-1" {
		t.Errorf("via %q, client %q", got.header.Get("X-Supatype-Via"), got.header.Get("X-Supatype-Mcp-Client"))
	}
}

// Sign-out stops data at once, and a check that cannot be answered stops it too.
func TestEveryDataCallChecksTheSession(t *testing.T) {
	c := restCall{method: http.MethodGet, target: "/rest/v1/task?select=id"}

	a := newAppRig(t, appManifest())
	if code, _, _ := c.send(t, a, c.token(t)); code != http.StatusOK {
		t.Fatalf("live session: status %d", code)
	}
	if a.sessions.called() != 1 {
		t.Errorf("session checked %d times, want 1", a.sessions.called())
	}

	a = newAppRig(t, appManifest())
	a.sessions.ended = map[string]bool{appSessionID: true}
	code, _, body := c.send(t, a, c.token(t))
	if code != http.StatusUnauthorized {
		t.Errorf("signed out: status %d %v, want 401", code, body)
	}
	if _, ok := a.lastHit(); ok {
		t.Errorf("signed out: reached the data API")
	}

	a = newAppRig(t, appManifest())
	a.sessions.err = errSessionStore
	if code, _, _ := c.send(t, a, c.token(t)); code != http.StatusServiceUnavailable {
		t.Errorf("check down: status %d, want 503", code)
	}
	if _, ok := a.lastHit(); ok {
		t.Errorf("check down: reached the data API")
	}
}

// An API key token has no session, so the check is skipped for it; its client id says it is one.
func TestAnAPIKeyTokenSkipsTheSessionCheckOnData(t *testing.T) {
	a := newAppRig(t, appManifest())
	token := signApp(t, appClaims(without("session_id"), withClaim("client_id", "api-key:k1")))
	code, _, body := restCall{method: http.MethodGet, target: "/rest/v1/task?select=id"}.send(t, a, token)
	if code != http.StatusOK {
		t.Fatalf("status %d %v", code, body)
	}
	if a.sessions.called() != 0 {
		t.Errorf("the session was checked for a token with none")
	}
	got, _ := a.lastHit()
	if got.header.Get("X-Supatype-Mcp-Client") != "api-key:k1" {
		t.Errorf("client %q", got.header.Get("X-Supatype-Mcp-Client"))
	}
}

// A token for no session that does not say it is an API key is refused, not skipped.
func TestASessionlessTokenThatIsNotAnAPIKeyIsRefusedOnData(t *testing.T) {
	a := newAppRig(t, appManifest())
	token := signApp(t, appClaims(without("session_id")))
	code, _, _ := restCall{method: http.MethodGet, target: "/rest/v1/task?select=id"}.send(t, a, token)
	if code != http.StatusUnauthorized {
		t.Errorf("status %d, want 401", code)
	}
	if _, ok := a.lastHit(); ok {
		t.Errorf("reached the data API")
	}
}

// With the app MCP off, or the token not good, the data API is not reached.
func TestTheDataAPIIsNotReachedWhenTheAppMCPIsOffOrTheTokenIsBad(t *testing.T) {
	off := appManifest()
	off.MCPApp.Enabled = false
	c := restCall{method: http.MethodGet, target: "/rest/v1/task?select=id"}
	a := newAppRig(t, off)
	if code, _, body := c.send(t, a, c.token(t)); code != http.StatusNotFound || body["error"] != "app_mcp_off" {
		t.Errorf("off: status %d %v, want 404 app_mcp_off", code, body)
	}
	for name, mutate := range map[string]func(jwt.MapClaims){
		"expired":        withClaim("exp", time.Now().Add(-time.Minute).Unix()),
		"another issuer": withClaim("iss", "https://evil.example/auth/v1"),
		"no subject":     without("sub"),
	} {
		a := newAppRig(t, appManifest())
		if code, _, _ := c.send(t, a, signApp(t, appClaims(mutate))); code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, code)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", name)
		}
	}
}

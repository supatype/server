package appmcp

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// readFixture reads a file the monorepo's tests share with this one.
func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name) // #nosec G304 -- a fixture name this test file passes
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// canonical is JSON with its keys in a fixed order, so two spellings of one value compare equal.
func canonical(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var back any
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(back)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// goldenTool is one entry of the monorepo's golden tool list.
type goldenTool struct {
	Name         string          `json:"name"`
	Title        string          `json:"title"`
	Description  string          `json:"description"`
	Annotations  json.RawMessage `json:"annotations"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
}

// toolsRig is the rig serving the monorepo's own manifest for custom tools.
func toolsRig(t *testing.T, mutate func(*Deps)) *rig {
	t.Helper()
	r := newRig(t, mutate)
	r.gw.manifest = string(readFixture(t, "mcp-app-tools-manifest.json"))
	return r
}

// The server's tool list for the monorepo's manifest is the monorepo's golden list: names,
// titles, descriptions, input schemas, annotations (which carry the title too) and output schemas, for every tool but _bulk, which the
// bulk upsert work adds. Nothing may differ.
func TestTheToolListMatchesTheMonorepoGolden(t *testing.T) {
	var golden []goldenTool
	if err := json.Unmarshal(readFixture(t, "mcp-app-tools-golden.json"), &golden); err != nil {
		t.Fatal(err)
	}
	served := toolNames(t, toolsRig(t, nil).connect(t, token(t, "u1", nil)))
	checked := 0
	for _, want := range golden {
		if strings.HasSuffix(want.Name, "_bulk") {
			continue
		}
		got, ok := served[want.Name]
		if !ok {
			t.Errorf("%s is in the golden list and not served", want.Name)
			continue
		}
		checked++
		if got.Title != want.Title {
			t.Errorf("%s title = %q, want %q", want.Name, got.Title, want.Title)
		}
		if got.Description != want.Description {
			t.Errorf("%s description = %q, want %q", want.Name, got.Description, want.Description)
		}
		if g, w := hintsOf(t, got.Annotations), hintsOf(t, want.Annotations); g != w {
			t.Errorf("%s annotations = %s, want %s", want.Name, g, w)
		}
		if g, w := canonical(t, got.InputSchema), canonicalRaw(t, want.InputSchema); g != w {
			t.Errorf("%s input schema = %s, want %s", want.Name, g, w)
		}
		if want.OutputSchema != nil {
			if g, w := canonical(t, got.OutputSchema), canonicalRaw(t, want.OutputSchema); g != w {
				t.Errorf("%s output schema = %s, want %s", want.Name, g, w)
			}
		}
	}
	if checked != len(golden)-1 {
		t.Errorf("compared %d tools, the golden list has %d and one is _bulk", checked, len(golden))
	}
	for name := range served {
		if !inGolden(golden, name) {
			t.Errorf("%s is served and not in the golden list", name)
		}
	}
}

func canonicalRaw(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return canonical(t, v)
}

func inGolden(golden []goldenTool, name string) bool {
	for _, g := range golden {
		if g.Name == name {
			return true
		}
	}
	return false
}

func TestCustomToolsFollowTheScopesAndTheDeclaredHints(t *testing.T) {
	r := toolsRig(t, nil)
	r.gw.manifest = strings.Replace(string(readFixture(t, "mcp-app-tools-manifest.json")),
		`"read_only": true,
      "destructive": false,
      "confirm": false,
      "max_output_bytes": 131072
    },
    {
      "name": "entity_impact"`,
		`"read_only": false,
      "destructive": true,
      "confirm": true,
      "max_output_bytes": 131072
    },
    {
      "name": "entity_impact"`, 1)
	full := toolNames(t, r.connect(t, token(t, "u1", nil)))
	r.gw.verifyBody = `{"sub":"u2","email":"u2@example.test","client_id":"client-1","scopes":["mcp:read"]}`
	readOnly := toolNames(t, r.connect(t, token(t, "u2", nil)))
	if _, has := readOnly["summarise_week"]; has {
		t.Error("a writing tool is listed for a token that only reads")
	}
	if _, has := readOnly["entity_impact"]; !has {
		t.Error("a read-only tool is not listed for a read token")
	}
	tool := full["summarise_week"]
	if tool == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint || tool.Annotations.ReadOnlyHint {
		t.Fatalf("summarise_week = %+v, want a destructive writing tool", tool)
	}
	props, _ := schemaOf(t, tool)["properties"].(map[string]any)
	if _, has := props["confirm"]; !has || props["since"] == nil {
		t.Errorf("a tool that asks first lists its own properties and confirm, got %v", props)
	}
	if req, _ := schemaOf(t, tool)["required"].([]any); len(req) != 0 {
		t.Errorf("confirm must stay optional, required = %v", req)
	}
}

func TestACustomToolCallGoesToTheGatewayRouteWithItsArguments(t *testing.T) {
	r := toolsRig(t, nil)
	r.gw.restBody = `{"total": 3, "label": "héllo"}`
	cs := r.connect(t, token(t, "u1", nil))
	res := call(t, cs, "summarise_week", args{"since": "2026-11-24"})
	if got := structured(t, res)["total"]; string(got) != "3" {
		t.Errorf("structured total = %s, want 3", got)
	}
	seen := r.gw.seen("/app-mcp/tools/summarise_week")
	if len(seen) != 1 || seen[0].Method != http.MethodPost || seen[0].Body != `{"since":"2026-11-24"}` || !seen[0].Proved {
		t.Fatalf("gateway saw %+v", seen)
	}
	if entries := r.audit.all(); len(entries) < 1 || entries[len(entries)-1].Tool != "summarise_week" || entries[len(entries)-1].Operation != OpCall {
		t.Errorf("audit = %+v", entries)
	}
}

func TestACustomToolAnswerThatIsNotAnObjectIsText(t *testing.T) {
	r := toolsRig(t, nil)
	r.gw.restBody = `[{"a":1},{"a":2}]`
	res := call(t, r.connect(t, token(t, "u1", nil)), "entity_impact", args{"entity_id": "11111111-1111-1111-1111-111111111111"})
	if res.IsError || res.StructuredContent != nil || textOf(res) != `[{"a":1},{"a":2}]` {
		t.Errorf("result = %+v text %q", res, textOf(res))
	}
}

// R3.3 on the MCP side: an answer over the tool's own cap is cut at a UTF-8 boundary, loses its
// structured content, and ends with the label.
func TestAnAnswerOverTheToolsCapIsCutAndLabelled(t *testing.T) {
	r := toolsRig(t, nil)
	r.gw.manifest = strings.Replace(string(readFixture(t, "mcp-app-tools-manifest.json")), `"max_output_bytes": 131072`, `"max_output_bytes": 1024`, 2)
	r.gw.restBody = `{"text":"` + strings.Repeat("é", 2000) + `"}`
	res := call(t, r.connect(t, token(t, "u1", nil)), "summarise_week", nil)
	text := textOf(res)
	label := "\n[cut at 1024 bytes: max_output_bytes]"
	if res.IsError || res.StructuredContent != nil || !strings.HasSuffix(text, label) {
		t.Fatalf("result = %+v text tail %q", res, text[max(0, len(text)-60):])
	}
	body := strings.TrimSuffix(text, label)
	if len(body) > 1024 || !strings.HasPrefix(body, `{"text":"é`) || !isValidUTF8(body) {
		t.Errorf("cut text is %d bytes, valid utf8 %v", len(body), isValidUTF8(body))
	}
}

func isValidUTF8(s string) bool { return strings.ToValidUTF8(s, "�") == s }

// The gateway saying it left rows off is a cut too, even when what is left fits.
func TestRowsTheGatewayLeftOffAreLabelledEvenWhenWhatIsLeftFits(t *testing.T) {
	r := toolsRig(t, nil)
	r.gw.restBody = `[{"a":1}]`
	r.gw.restHeader = http.Header{"X-Supatype-Output-Cut": {"true"}}
	res := call(t, r.connect(t, token(t, "u1", nil)), "entity_impact", args{"entity_id": "11111111-1111-1111-1111-111111111111"})
	if !strings.HasSuffix(textOf(res), "[cut at 131072 bytes: max_output_bytes]") || res.StructuredContent != nil {
		t.Errorf("text = %q", textOf(res))
	}
}

func TestAGatewayRefusalOfACustomToolIsWordedForTheAgent(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{403, `{"error":"forbidden"}`, "your role may not call this tool"},
		{400, `{"error":"invalid_input","path":"records[0].title","message":"must be string, got number"}`, "the arguments are not valid at records[0].title: must be string, got number"},
		{400, `{"error":"tool_failed","message":"INSERT is not allowed in a non-volatile function"}`, "the tool failed: INSERT is not allowed in a non-volatile function"},
		{504, `{"error":"timeout"}`, "the tool took too long and was stopped"},
		{404, `{"error":"not_exposed"}`, "this is not exposed over the app MCP"},
	}
	for _, c := range cases {
		r := toolsRig(t, nil)
		r.gw.restStatus, r.gw.restBody = c.status, c.body
		res := call(t, r.connect(t, token(t, "u1", nil)), "summarise_week", nil)
		text := textOf(res)
		if !res.IsError || !strings.Contains(text, c.want) {
			t.Errorf("%d %s: result error=%v %q, want %q", c.status, c.body, res.IsError, text, c.want)
		}
		if c.status == http.StatusGatewayTimeout {
			if strings.Contains(text, "rolled back") {
				t.Errorf("%d %s: %q claims the tool rolled back, but a function may have written records before its timeout", c.status, c.body, text)
			}
			if !strings.Contains(text, "may already have written") || !strings.Contains(text, "check before retrying") {
				t.Errorf("%d %s: %q does not warn that earlier writes may remain", c.status, c.body, text)
			}
		}
	}
}

// A tool with confirm asks first, as delete does, and runs only on confirm: true.
func TestAToolThatAsksFirstDoesNotCallTheGatewayUntilConfirmed(t *testing.T) {
	r := toolsRig(t, nil)
	r.gw.manifest = strings.Replace(string(readFixture(t, "mcp-app-tools-manifest.json")),
		`"destructive": false,
      "confirm": false,
      "max_output_bytes": 131072
    },
    {
      "name": "entity_impact"`,
		`"destructive": true,
      "confirm": true,
      "max_output_bytes": 131072
    },
    {
      "name": "entity_impact"`, 1)
	cs := r.connect(t, token(t, "u1", nil))
	res := call(t, cs, "summarise_week", args{"since": "x"})
	if !res.IsError || !strings.Contains(textOf(res), "confirm: true") {
		t.Fatalf("an unconfirmed call = %+v %q", res, textOf(res))
	}
	if n := len(r.gw.seen("/app-mcp/tools/")); n != 0 {
		t.Fatalf("the unconfirmed call reached the gateway %d times", n)
	}
	r.gw.restBody = `{"ok":true}`
	structured(t, call(t, cs, "summarise_week", args{"since": "x", "confirm": true}))
	seen := r.gw.seen("/app-mcp/tools/")
	if len(seen) != 1 || seen[0].Body != `{"since":"x"}` {
		t.Errorf("a confirmed call sends the arguments without confirm, got %+v", seen)
	}
}

// R3.4: eight calls at once from one user with perUserInFlight 2 reach the gateway twice. The other six
// are refused by the limit, before the gateway or any SQL behind it is asked.
func TestTheInFlightLimitTurnsAwayTheCallsPastItBeforeTheGateway(t *testing.T) {
	r := toolsRig(t, nil)
	tok := token(t, "u1", nil)
	r.gw.blockToken, r.gw.restDelay, r.gw.restEntered = tok, make(chan struct{}), make(chan struct{}, 8)
	r.gw.manifest = withInFlightLimit(string(readFixture(t, "mcp-app-tools-manifest.json")), 2)
	sessions := make([]*sdk.ClientSession, 8)
	for i := range sessions {
		sessions[i] = r.connect(t, tok)
	}
	var wg sync.WaitGroup
	results := make([]*sdk.CallToolResult, len(sessions))
	for i, cs := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = call(t, cs, "entity_impact", args{"entity_id": "11111111-1111-1111-1111-111111111111"})
		}()
	}
	for range 2 {
		select {
		case <-r.gw.restEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("two calls never reached the gateway")
		}
	}
	time.Sleep(200 * time.Millisecond)
	close(r.gw.restDelay)
	wg.Wait()
	refused := 0
	for _, res := range results {
		if res.IsError && strings.Contains(textOf(res), "too many") {
			refused++
		}
	}
	if n := len(r.gw.seen("/app-mcp/tools/")); n != 2 || refused != 6 {
		t.Errorf("the gateway saw %d calls and %d were refused, want 2 and 6", n, refused)
	}
}

func withInFlightLimit(manifest string, n int) string {
	return strings.Replace(manifest, `"tools": [`, `"limits": {"per_user_in_flight": `+strconv.Itoa(n)+`}, "tools": [`, 1)
}

// hintsOf is annotations with the MCP defaults left out: readOnlyHint and idempotentHint are false
// unless said, so a spelling that says false and one that says nothing are the same annotation.
func hintsOf(t *testing.T, annotations any) string {
	t.Helper()
	raw, err := json.Marshal(annotations)
	if err != nil {
		t.Fatal(err)
	}
	var hints map[string]json.RawMessage
	if err := json.Unmarshal(raw, &hints); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"readOnlyHint", "idempotentHint"} {
		if string(hints[name]) == "false" {
			delete(hints, name)
		}
	}
	return canonical(t, hints)
}

func TestTitleOfToolNameFollowsTheTypeScriptDerivation(t *testing.T) {
	for name, want := range map[string]string{
		"summarise_week":   "Summarise week",
		"close-sprint":     "Close sprint",
		"entity_impact_v2": "Entity impact v2",
		"whoami":           "Whoami",
		"getHTTPStatus":    "GetHTTPStatus",
		"a__b--c":          "A b c",
		"_lead":            "Lead",
		"__":               "__",
		"":                 "",
	} {
		if got := titleOfToolName(name); got != want {
			t.Errorf("titleOfToolName(%q) = %q, want %q", name, got, want)
		}
	}
}

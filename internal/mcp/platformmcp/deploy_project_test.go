package platformmcp

import (
	"encoding/json"
	"strings"
	"testing"
)

var projectToolArgs = map[string]map[string]any{
	"create_project": {"name": "Todo"},
	"allow_origins":  {"project": "shop", "origins": []string{"https://app.example.com"}},
}

func TestTheProjectToolsAreListedOnlyToAGrantThatHoldsMcpDeployAndAreNotDestructive(t *testing.T) {
	r := newRig(t, 0)
	write := toolNamesOf(t, r.connect(t, mint(t, writeClaims())))
	deploy := toolNamesOf(t, r.connect(t, mint(t, deployClaims())))
	for name := range projectToolArgs {
		if write[name] != nil {
			t.Errorf("%s is listed to a write grant", name)
		}
		tool := deploy[name]
		if tool == nil || tool.Title == "" || tool.Annotations == nil || tool.Annotations.ReadOnlyHint || *tool.Annotations.DestructiveHint {
			t.Errorf("%s: %+v", name, tool)
			continue
		}
		raw, _ := json.Marshal(tool.InputSchema)
		if strings.Contains(string(raw), `"environment"`) {
			t.Errorf("%s takes an environment: %s", name, raw)
		}
	}
}

func TestTheProjectToolsMakeOneProvenCallAsTheCaller(t *testing.T) {
	cases := []struct {
		tool, uri, body string
		args            map[string]any
	}{
		{"create_project", "/internal/mcp/account/projects", `{"name":"Todo"}`, map[string]any{"name": " Todo "}},
		{"create_project", "/internal/mcp/account/projects", `{"name":"Todo","organisation":"o1","region":"eu-hel","starter":"blog"}`,
			map[string]any{"name": "Todo", "organisation": "o1", "region": "eu-hel", "starter": "blog"}},
		{"allow_origins", "/internal/mcp/deploy/shop/production/cors-origins", `{"origins":["https://app.example.com"]}`, projectToolArgs["allow_origins"]},
	}
	for _, c := range cases {
		r := newRig(t, 0)
		r.cp.reply(201, `{"data":{"ref":"abcd","status":"provisioning"}}`)
		token := mint(t, deployClaims())
		res := callTool(t, r.connect(t, token), c.tool, c.args)
		if res.IsError || !strings.Contains(textOf(res), `"ref":"abcd"`) {
			t.Fatalf("%s: %s", c.tool, textOf(res))
		}
		got := r.cp.only(t)
		if got.method != "POST" || got.uri != c.uri || got.auth != "Bearer "+token || got.proof == "" {
			t.Errorf("%s: call %+v", c.tool, got)
		}
		sameJSON(t, got.body, c.body)
	}
}

func TestTheProjectToolsRefuseBadArgumentsBeforeAnythingIsSent(t *testing.T) {
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, deployClaims()))
	six := []string{"https://a.b", "https://c.d", "https://e.f", "https://g.h", "https://i.j", "https://k.l"}
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"create_project", map[string]any{"name": " x "}},
		{"create_project", map[string]any{"name": strings.Repeat("x", 101)}},
		{"allow_origins", map[string]any{"project": "shop", "origins": []string{}}},
		{"allow_origins", map[string]any{"project": "shop", "origins": six}},
		{"allow_origins", map[string]any{"project": "shop", "origins": []string{"https://*.lovable.app"}}},
		{"allow_origins", map[string]any{"project": "../x", "origins": []string{"https://a.b"}}},
	} {
		if res := callTool(t, cs, c.tool, c.args); !res.IsError {
			t.Errorf("%s took %v: %s", c.tool, c.args, textOf(res))
		}
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want none", n)
	}
}

func TestAnOriginWaitingForApprovalTellsTheAgentToAskAndCallAgainWithTheSameArguments(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(202, `{"error":"approval_required","plan":{"id":"p-1","approvalUrl":"https://studio.example.test/p-1","expiresAt":"2026-12-27T16:00:00Z"}}`)
	res := callTool(t, r.connect(t, mint(t, deployClaims())), "allow_origins", projectToolArgs["allow_origins"])
	text := textOf(res)
	if res.IsError || !strings.Contains(text, "https://studio.example.test/p-1") || !strings.Contains(text, "call allow_origins again with the same arguments") {
		t.Errorf("error=%v %q", res.IsError, text)
	}
}

func TestEveryRefusalOfTheProjectRoutesReachesTheAgentWithItsAdvice(t *testing.T) {
	for code := range projectAdvice {
		tool := "create_project"
		if strings.Contains(code, "origin") && code != "organisation_required" {
			tool = "allow_origins"
		}
		r := newRig(t, 0)
		r.cp.reply(409, `{"error":"`+code+`","message":"the control plane says so"}`)
		res := callTool(t, r.connect(t, mint(t, deployClaims())), tool, projectToolArgs[tool])
		if text := textOf(res); !res.IsError || !strings.Contains(text, "the control plane says so") || !strings.Contains(text, projectAdvice[code]) {
			t.Errorf("%s: error=%v %q", code, res.IsError, text)
		}
	}
}

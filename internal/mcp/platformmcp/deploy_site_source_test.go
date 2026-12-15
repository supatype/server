package platformmcp

import (
	"strings"
	"testing"
)

func TestSiteSourceToolsRefuseWhatIsWrongBeforeAnythingIsSent(t *testing.T) {
	file := func(path, enc string) []map[string]any {
		f := map[string]any{"path": path, "content": "x"}
		if enc != "" {
			f["encoding"] = enc
		}
		return []map[string]any{f}
	}
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"stage_site_source", map[string]any{"base": "live"}},
		{"stage_site_source", map[string]any{"base": "empty", "files": file(" ", "")}},
		{"stage_site_source", map[string]any{"base": "empty", "files": file("src/index.ts", "latin1")}},
		{"stage_site_source", map[string]any{"base": "empty", "remove": []string{" "}}},
		{"stage_site_source", map[string]any{"base": "empty", "build": map[string]any{"packageManager": "pip"}}},
		{"stage_site_source", map[string]any{"base": "empty", "build": map[string]any{"framework": ""}}},
		{"stage_site_source", map[string]any{"base": "empty", "build": map[string]any{"buildCommand": "bad\x00command"}}},
		{"rebuild_site", map[string]any{"sourceSha256": "../x"}},
		{"rebuild_site", map[string]any{"sourceSha256": "abc"}},
		{"rebuild_site", map[string]any{"sourceSha256": strings.Repeat("A", 64)}},
		{"get_site_build", map[string]any{"id": "../x"}},
		{"get_site_build", map[string]any{"id": ""}},
		{"list_site_builds", map[string]any{"limit": 51}},
		{"list_site_builds", map[string]any{"limit": -1}},
		{"apply_site_source_plan", map[string]any{"plan": "../x"}},
		{"apply_site_source_plan", map[string]any{}},
	}
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, deployClaims()))
	for _, c := range cases {
		if res := callTool(t, cs, c.tool, siteInput(c.args)); !res.IsError {
			t.Errorf("%s %v was accepted: %s", c.tool, c.args, textOf(res))
		}
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want none", n)
	}
}

func TestStageSiteSourceMayCarryUpTo7MiBAndNotMore(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(200, `{"data":{"sourceSha256":"abc","fileCount":1,"sizeBytes":10,"approved":true,"pendingApproval":false}}`)
	cs := r.connect(t, mint(t, deployClaims()))
	// The larger request limit is given once the control plane has accepted the token, so one call comes first.
	callTool(t, cs, "list_migrations", siteInput(nil))
	stage := func(size int) string {
		res := callTool(t, cs, "stage_site_source", siteInput(map[string]any{"base": "empty", "files": []map[string]any{{"path": "src/app.bin", "content": bigFile(size), "encoding": "base64"}}}))
		if res.IsError {
			return textOf(res)
		}
		return ""
	}
	if msg := stage(5 << 20); msg != "" {
		t.Fatalf("a 5 MiB stage source call was refused: %.200s", msg)
	}
	if got := r.cp.requests()[1]; len(got.body) < 5<<20 {
		t.Errorf("control plane got %d bytes, want the whole 5 MiB", len(got.body))
	}
	if msg := stage(7<<20 + 10); !strings.Contains(msg, "too_large") {
		t.Errorf("a stage source call over 7 MiB: %.200s", msg)
	}
	if n := len(r.cp.requests()); n != 2 {
		t.Errorf("%d control plane calls, want 2: the oversized call must not be sent", n)
	}
}

func TestSiteSourceCallsAreShortLikeTheSiteTools(t *testing.T) {
	for _, tool := range []string{"stage_site_source", "rebuild_site", "get_site_source", "list_site_builds", "get_site_build", "apply_site_source_plan"} {
		for _, c := range routeCases {
			if c.tool == tool && requestOf(t, c).long {
				t.Errorf("%s %v gets the long timeout", c.tool, c.args)
			}
		}
	}
}

func TestRebuildSiteApprovalIsAskedForWithTheSameArguments(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(202, `{"error":"approval_required","plan":{"id":"p-9","needsApproval":true,"approvalUrl":"https://studio.example.test/project/st1/deploy-plans/p-9","expiresAt":"2026-12-10T12:30:00Z"}}`)
	res := callTool(t, r.connect(t, mint(t, deployClaims())), "rebuild_site", map[string]any{"project": "shop", "environment": "production"})
	text := textOf(res)
	if res.IsError || !strings.Contains(text, "call rebuild_site again with the same arguments") || !strings.Contains(text, "deploy-plans/p-9") {
		t.Errorf("error=%v %s", res.IsError, text)
	}
}

func TestEverySiteSourceRefusalCodeReachesTheAgentWithItsAdvice(t *testing.T) {
	cases := []struct {
		tool   string
		args   map[string]any
		code   string
		status int
	}{
		{"stage_site_source", map[string]any{"files": []map[string]any{{"path": "src/index.ts", "content": "x"}}}, "invalid_path", 400},
		{"stage_site_source", map[string]any{"files": []map[string]any{{"path": "src/index.ts", "content": "x"}}}, "invalid_source", 400},
		{"stage_site_source", map[string]any{"files": []map[string]any{{"path": "src/index.ts", "content": "x"}}}, "source_file_too_large", 413},
		{"stage_site_source", map[string]any{"files": []map[string]any{{"path": "src/index.ts", "content": "x"}}}, "source_missing", 409},
		{"stage_site_source", map[string]any{"files": []map[string]any{{"path": "src/index.ts", "content": "x"}}}, "too_large", 413},
		{"rebuild_site", map[string]any{}, "no_source", 409},
		{"rebuild_site", map[string]any{}, "source_changed", 409},
		{"rebuild_site", map[string]any{}, "source_missing", 404},
		{"rebuild_site", map[string]any{}, "source_approved", 409},
		{"rebuild_site", map[string]any{}, "secrets_changed", 409},
		{"rebuild_site", map[string]any{}, "plan_expired", 410},
		{"get_site_build", map[string]any{"id": "build-1"}, "not_found", 404},
	}
	for _, c := range cases {
		t.Run(c.tool+"/"+c.code, func(t *testing.T) {
			if deployAdvice[c.code] == "" {
				t.Fatalf("no advice for %s", c.code)
			}
			r := newRig(t, 0)
			r.cp.reply(c.status, `{"error":"`+c.code+`","message":"the control plane says so"}`)
			res := callTool(t, r.connect(t, mint(t, deployClaims())), c.tool, siteInput(c.args))
			text := textOf(res)
			if !res.IsError || !strings.Contains(text, c.code+":") || !strings.Contains(text, "the control plane says so") || !strings.Contains(text, deployAdvice[c.code]) {
				t.Errorf("error=%v %q", res.IsError, text)
			}
		})
	}
}

package platformmcp

import (
	"strings"
	"testing"
)

func siteInput(extra map[string]any) map[string]any {
	in := map[string]any{"project": "shop", "environment": "staging"}
	for k, v := range extra {
		in[k] = v
	}
	return in
}

func TestSiteToolsRefuseWhatIsWrongBeforeAnythingIsSent(t *testing.T) {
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
		{"stage_site_files", map[string]any{}},
		{"stage_site_files", map[string]any{"files": file(" ", "")}},
		{"stage_site_files", map[string]any{"files": file("a.html", "latin1")}},
		{"stage_site_files", map[string]any{"files": file("a.html", ""), "base": "production"}},
		{"stage_site_files", map[string]any{"files": file("a.html", ""), "draft": "../x"}},
		{"publish_site", map[string]any{}},
		{"publish_site", map[string]any{"draft": "a/b"}},
		{"rollback_site", map[string]any{"to": "../../x"}},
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

func TestStageSiteFilesMayCarryMoreThanOtherDeployCallsButNotMoreThan7MiB(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(200, `{"data":{"draft":{"id":"d"}}}`)
	cs := r.connect(t, mint(t, deployClaims()))
	// The larger request limit is given once the control plane has accepted the token, so one call comes first.
	callTool(t, cs, "list_migrations", siteInput(nil))
	stage := func(size int) string {
		res := callTool(t, cs, "stage_site_files", siteInput(map[string]any{"files": []map[string]any{{"path": "a.bin", "content": bigFile(size), "encoding": "base64"}}}))
		if res.IsError {
			return textOf(res)
		}
		return ""
	}
	if msg := stage(5 << 20); msg != "" {
		t.Fatalf("a 5 MiB stage call was refused: %.200s", msg)
	}
	if got := r.cp.requests()[1]; len(got.body) < 5<<20 {
		t.Errorf("control plane got %d bytes, want the whole 5 MiB", len(got.body))
	}
	if msg := stage(7<<20 + 10); !strings.Contains(msg, "too_large") {
		t.Errorf("a stage call over 7 MiB: %.200s", msg)
	}
	if n := len(r.cp.requests()); n != 2 {
		t.Errorf("%d control plane calls, want 2 (the first, and the 5 MiB one): the oversized call must not be sent", n)
	}
}

func TestAnApprovedSitePublishIsAskedForWithTheSameArguments(t *testing.T) {
	for _, tool := range []string{"publish_site", "rollback_site"} {
		t.Run(tool, func(t *testing.T) {
			r := newRig(t, 0)
			r.cp.reply(202, `{"error":"approval_required","plan":{"id":"p-9","needsApproval":true,"approvalUrl":"https://studio.example.test/project/st1/deploy-plans/p-9","expiresAt":"2026-12-10T12:30:00Z"}}`)
			res := callTool(t, r.connect(t, mint(t, deployClaims())), tool, map[string]any{"project": "shop", "environment": "production", "draft": "d-1"})
			text := textOf(res)
			if res.IsError || !strings.Contains(text, "call "+tool+" again with the same arguments") || !strings.Contains(text, "deploy-plans/p-9") {
				t.Errorf("error=%v %s", res.IsError, text)
			}
		})
	}
}

func TestEverySiteRefusalCodeReachesTheAgentWithItsAdvice(t *testing.T) {
	codes := map[string]int{
		"draft_expired": 410, "too_many_drafts": 409, "draft_changed": 409, "not_a_draft": 409, "not_publishable": 409, "blobs_missing": 409,
		"invalid_path": 400, "precompressed_sibling": 409, "precompressed_refused": 400, "site_file_too_large": 413, "site_too_large": 413, "site_too_many_files": 413,
		"already_live": 400, "no_previous": 404, "not_finalized": 400, "not_found": 404, "pointer_not_pushed": 502, "retry": 503,
	}
	for code, status := range codes {
		t.Run(code, func(t *testing.T) {
			if deployAdvice[code] == "" {
				t.Fatalf("no advice for %s", code)
			}
			r := newRig(t, 0)
			r.cp.reply(status, `{"error":"`+code+`","message":"the control plane says so"}`)
			res := callTool(t, r.connect(t, mint(t, deployClaims())), "publish_site", siteInput(map[string]any{"draft": "d-1"}))
			text := textOf(res)
			if !res.IsError || !strings.Contains(text, code+":") || !strings.Contains(text, "the control plane says so") || !strings.Contains(text, deployAdvice[code]) {
				t.Errorf("error=%v %q", res.IsError, text)
			}
		})
	}
}

func TestSiteToolDescriptionsWarnThatASiteIsPublicAndNeverToSendSecrets(t *testing.T) {
	for _, tool := range siteTools() {
		for _, want := range []string{"public", ".env", "CLI"} {
			if !strings.Contains(tool.description, want) {
				t.Errorf("%s description lacks %q", tool.name, want)
			}
		}
	}
}

func TestAFileOfHTMLIsSentAsWrittenNotWithItsBracketsEscaped(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(200, `{"data":{"draft":{"id":"d"}}}`)
	const page = `<a href="/?a=1&b=2">x</a>`
	res := callTool(t, r.connect(t, mint(t, deployClaims())), "stage_site_files", siteInput(map[string]any{"files": []map[string]any{{"path": "index.html", "content": page}}}))
	if res.IsError {
		t.Fatal(textOf(res))
	}
	body := r.cp.only(t).body
	if !strings.Contains(body, `<a href=\"/?a=1&b=2\">x</a>`) || strings.Contains(body, `\u003c`) || strings.Contains(body, `\u0026`) {
		t.Errorf("the body escapes HTML characters: %s", body)
	}
}

package platformmcp

import (
	"slices"
	"strings"
	"testing"
)

func settingsArgs(section, key string, value any) map[string]any {
	return map[string]any{"project": "shop", "environment": "staging", "section": section, "key": key, "value": value}
}

var invalidSettingCases = []map[string]any{
	settingsArgs("nope", "enabled", true),
	settingsArgs("appMcp", "nope", true),
	settingsArgs("appMcp", "enabled", "yes"),
	settingsArgs("appMcp", "enabled", nil),
	settingsArgs("appMcp", "name", " "),
	settingsArgs("appMcp", "instructions", 5),
	settingsArgs("appMcp", "consentUrl", "not-a-url"),
	settingsArgs("appMcp", "consentUrl", "http://app.example/consent"),
	settingsArgs("appMcp", "consentUrl", "https://user:pw@app.example/consent"),
	settingsArgs("appMcp", "dynamicRegistration", 1),
	settingsArgs("appMcp", "limits", map[string]any{"perUserInFlight": 0}),
	settingsArgs("appMcp", "limits", map[string]any{"perUserInFlight": 1.5}),
	settingsArgs("appMcp", "limits", map[string]any{"unknown": 1}),
	settingsArgs("appMcp", "limits", []string{"a"}),
	settingsArgs("publishing", "draftVisibility", "admin"),
	settingsArgs("publishing", "draftVisibility", []any{"admin", 1}),
	settingsArgs("publishing", "draftVisibility", []string{"admin", "anon"}),
	settingsArgs("publishing", "draftVisibility", []string{"admin", "admin"}),
	settingsArgs("publishing", "previewDefaultTtl", 0),
	settingsArgs("publishing", "previewMaxRecordTtl", -1),
	settingsArgs("publishing", "previewMaxProjectTtl", 1.5),
	settingsArgs("publishing", "previewAllowProjectScope", "true"),
	settingsArgs("realtime", "channels", "strict"),
	settingsArgs("realtime", "channels", true),
	settingsArgs("realtime", "recheckSeconds", 0),
	settingsArgs("realtime", "recheckSeconds", 86401),
	settingsArgs("realtime", "recheckSeconds", 1.5),
	settingsArgs("site", "nope", []string{}),
	settingsArgs("site", "frameAncestors", "https://a.example"),
	settingsArgs("site", "frameAncestors", []any{"https://a.example", 1}),
	settingsArgs("site", "frameAncestors", []any{"https://a.example", nil}),
	settingsArgs("site", "frameAncestors", []string{"https://a.example/page"}),
	settingsArgs("site", "frameAncestors", []string{"https://A.example"}),
	settingsArgs("site", "frameAncestors", []string{"https://a;script-src"}),
	settingsArgs("site", "frameAncestors", slices.Repeat([]string{"https://a.example"}, maxFrameAncestors+1)),
}

var validSettingCases = []map[string]any{
	settingsArgs("appMcp", "enabled", true),
	settingsArgs("appMcp", "name", "Acme Tasks"),
	settingsArgs("appMcp", "instructions", "Manage tasks."),
	settingsArgs("appMcp", "consentUrl", "https://app.example/consent"),
	settingsArgs("appMcp", "consentUrl", "http://localhost:3000/consent"),
	settingsArgs("appMcp", "dynamicRegistration", false),
	settingsArgs("appMcp", "limits", map[string]any{"perUserInFlight": 2, "perUserPerMinute": 60, "perProjectInFlight": 64}),
	settingsArgs("publishing", "draftVisibility", []string{}),
	settingsArgs("publishing", "draftVisibility", []string{"owner", "admin", "developer", "editor", "viewer"}),
	settingsArgs("publishing", "previewDefaultTtl", 900),
	settingsArgs("publishing", "previewMaxRecordTtl", 604800),
	settingsArgs("publishing", "previewMaxProjectTtl", 86400),
	settingsArgs("publishing", "previewAllowProjectScope", false),
	settingsArgs("realtime", "channels", "open"),
	settingsArgs("realtime", "channels", "declared"),
	settingsArgs("realtime", "recheckSeconds", 300),
	settingsArgs("realtime", "recheckSeconds", 1),
	settingsArgs("realtime", "recheckSeconds", 86400),
	settingsArgs("site", "frameAncestors", []string{}),
	settingsArgs("site", "frameAncestors", []string{"https://partner.example.com", "http://localhost:3000"}),
	settingsArgs("site", "frameAncestors", []string{"*"}),
}

func TestSettingsToolsRefuseValuesThatAreNotValidBeforeAnythingIsSent(t *testing.T) {
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, deployClaims()))
	for _, args := range invalidSettingCases {
		if res := callTool(t, cs, "update_project_setting", args); !res.IsError {
			t.Errorf("%v was accepted: %s", args, textOf(res))
		}
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want none", n)
	}
}

func TestSettingsToolsAcceptTheContractValues(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(200, `{"data":{"ok":true}}`)
	cs := r.connect(t, mint(t, deployClaims()))
	for _, args := range validSettingCases {
		if res := callTool(t, cs, "update_project_setting", args); res.IsError {
			t.Errorf("%v was refused: %s", args, textOf(res))
		}
	}
}

func TestUpdateSettingCanAskToUnlockBeforeWriting(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(200, `{"data":{"ok":true}}`)
	cs := r.connect(t, mint(t, deployClaims()))
	args := settingsArgs("publishing", "previewDefaultTtl", 900)
	args["unlock"] = true
	if res := callTool(t, cs, "update_project_setting", args); res.IsError {
		t.Fatalf("update with unlock: %s", textOf(res))
	}
	got := r.cp.requests()
	if len(got) != 2 {
		t.Fatalf("%d requests, want unlock then put: %v", len(got), got)
	}
	if got[0].method != "POST" || got[0].uri != stagingDeploy+"/settings/publishing/previewDefaultTtl/unlock" || got[0].body != "" {
		t.Errorf("unlock call = %+v", got[0])
	}
	if got[1].method != "PUT" || got[1].uri != stagingDeploy+"/settings/publishing/previewDefaultTtl" || got[1].body != `{"value":900}` {
		t.Errorf("put call = %+v", got[1])
	}
}

func TestAnUnlockRefusalStopsBeforeTheWrite(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(403, `{"error":"owner_only","message":"only an owner may unlock"}`)
	cs := r.connect(t, mint(t, deployClaims()))
	args := settingsArgs("realtime", "channels", "declared")
	args["unlock"] = true
	res := callTool(t, cs, "update_project_setting", args)
	text := textOf(res)
	if !res.IsError || !strings.Contains(text, "owner_only:") || !strings.Contains(text, deployAdvice["owner_only"]) {
		t.Errorf("result = %q", text)
	}
	if n := len(r.cp.requests()); n != 1 {
		t.Errorf("%d requests, want only the attempted unlock", n)
	}
}

func TestSettingsRefusalCodesReachTheAgentWithAdvice(t *testing.T) {
	for code, status := range map[string]int{"config_locked": 409, "owner_only": 403} {
		t.Run(code, func(t *testing.T) {
			r := newRig(t, 0)
			r.cp.reply(status, `{"error":"`+code+`","message":"the control plane says so"}`)
			cs := r.connect(t, mint(t, deployClaims()))
			res := callTool(t, cs, "update_project_setting", settingsArgs("appMcp", "enabled", true))
			text := textOf(res)
			if !res.IsError || !strings.Contains(text, code+":") || !strings.Contains(text, deployAdvice[code]) {
				t.Errorf("result = %q", text)
			}
		})
	}
}

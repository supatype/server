package platformmcp

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const previewTool = "create_preview_environment"

func TestThePreviewToolIsListedOnlyToAGrantThatHoldsMcpDeploy(t *testing.T) {
	cases := []struct {
		name   string
		claims jwt.MapClaims
		want   bool
	}{
		{"read only", claims(), false},
		{"read and write", writeClaims(), false},
		{"deploy beside write", deployClaims(), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, 0)
			if _, got := toolNamesOf(t, r.connect(t, mint(t, c.claims)))[previewTool]; got != c.want {
				t.Errorf("listed = %v, want %v", got, c.want)
			}
		})
	}
}

func TestAGrantWithoutDeployCannotCallThePreviewToolByName(t *testing.T) {
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, writeClaims()))
	if res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: previewTool, Arguments: map[string]any{"project": "shop"}}); err == nil && !res.IsError {
		t.Errorf("a write grant created a preview: %s", textOf(res))
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want none", n)
	}
}

func TestThePreviewToolIsAWriteThatIsNotDestructiveAndTakesNoEnvironment(t *testing.T) {
	r := newRig(t, 0)
	tool := toolNamesOf(t, r.connect(t, mint(t, deployClaims())))[previewTool]
	if tool == nil || tool.Title == "" || tool.Annotations == nil || tool.Annotations.ReadOnlyHint {
		t.Fatalf("tool %+v", tool)
	}
	if d := tool.Annotations.DestructiveHint; d == nil || *d {
		t.Errorf("destructiveHint = %v, want false: it creates an environment and changes nothing that exists", d)
	}
	raw, _ := json.Marshal(tool.InputSchema)
	var s struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Properties["environment"]; ok {
		t.Errorf("the schema names an environment: %s", raw)
	}
	if len(s.Required) != 1 || s.Required[0] != "project" || s.Properties["copy_schema"] == nil {
		t.Errorf("required %v, properties %s", s.Required, raw)
	}
}

func TestThePreviewToolTellsTheAgentItsCostByTheHourAndWhereTheCopyStands(t *testing.T) {
	r := newRig(t, 0)
	desc := toolNamesOf(t, r.connect(t, mint(t, deployClaims())))[previewTool].Description
	for _, want := range []string{"0.01344 an hour for every hour it exists, awake or asleep", "outside the spend cap", "compute credit does not cover", "7 days", "owner or admin", "{state: pending}", "after it is built", "copy_failed", "never copied"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description lacks %q: %s", want, desc)
		}
	}
}

// The control plane's cost notice (previewCostNotice in supatype-cloud's plan-copy.ts), as its own test
// pins it in tests/fixtures/preview-cost-notice.txt. The same text is kept here: when the notice changes
// there, this fixture and previewCost change with it, and a test on either side fails until they do.
func TestThePreviewCostIsTheControlPlanesNoticeWordForWord(t *testing.T) {
	raw, err := os.ReadFile("testdata/preview_cost_notice.txt")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(raw))
	if got := strings.TrimSpace(previewCost); got != want {
		t.Errorf("previewCost =\n%q\nwant the control plane's notice\n%q", got, want)
	}
	r := newRig(t, 0)
	desc := toolNamesOf(t, r.connect(t, mint(t, deployClaims())))[previewTool].Description
	if !strings.HasPrefix(desc, want) {
		t.Errorf("the description does not open with the notice: %s", desc)
	}
	if strings.Contains(want, "\u2014") {
		t.Errorf("the notice has an em dash: %q", want)
	}
}

func TestThePreviewToolNamesAllSixCopyStatesAndSaysTheThreeThatCopyNothingMeanUseThePreviewAsItIs(t *testing.T) {
	r := newRig(t, 0)
	desc := toolNamesOf(t, r.connect(t, mint(t, deployClaims())))[previewTool].Description
	for _, state := range []string{"pending", "copied", "copy_failed", "not_requested", "production_has_no_schema", "preview_has_schema"} {
		if !strings.Contains(desc, state) {
			t.Errorf("description does not name the copy state %q: %s", state, desc)
		}
	}
	for _, want := range []string{"six states", "nothing was copied and nothing will be", "use the preview as it is"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description lacks %q: %s", want, desc)
		}
	}
}

func TestThePreviewToolCallsProductionsPreviewRouteWithTheCallersTokenAndAProof(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		body string
	}{
		{"default", map[string]any{"project": "shop"}, `{}`},
		{"no copy", map[string]any{"project": "shop", "copy_schema": false}, `{"copy_schema":false}`},
		{"copy", map[string]any{"project": "shop", "copy_schema": true}, `{"copy_schema":true}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, 0)
			r.cp.reply(201, `{"data":{"created":true,"billable":true,"environment":{"name":"preview","status":"provisioning"}}}`)
			token := mint(t, deployClaims())
			res := callTool(t, r.connect(t, token), previewTool, c.args)
			if res.IsError {
				t.Fatal(textOf(res))
			}
			got := r.cp.only(t)
			if got.method != "POST" || got.uri != "/internal/mcp/deploy/shop/production/preview" || got.auth != "Bearer "+token || got.proof == "" || got.cookie != "" {
				t.Errorf("call %+v", got)
			}
			sameJSON(t, got.body, c.body)
			if !strings.Contains(textOf(res), `"billable":true`) {
				t.Errorf("the answer does not reach the agent: %s", textOf(res))
			}
		})
	}
}

func TestThePreviewToolRefusesAProjectThatIsNotPlainBeforeAnythingIsSent(t *testing.T) {
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, deployClaims()))
	for _, project := range []string{"", "../x", "a/b", "a.b", "shop%2f"} {
		res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: previewTool, Arguments: map[string]any{"project": project}})
		if err == nil && !res.IsError {
			t.Errorf("accepted %q: %s", project, textOf(res))
		}
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want none", n)
	}
}

func TestEveryRefusalOfThePreviewRouteReachesTheAgentWithItsAdvice(t *testing.T) {
	codes := map[string]int{
		"environment_limit_reached": 403, "project_not_ready": 409, "no_deploy_role": 403, "deploy_not_granted": 403,
		"audit_unavailable": 503, "validation_error": 400, "not_found": 404,
	}
	for code, status := range codes {
		t.Run(code, func(t *testing.T) {
			if deployAdvice[code] == "" {
				t.Fatalf("no advice for %s", code)
			}
			r := newRig(t, 0)
			r.cp.reply(status, `{"error":"`+code+`","message":"the control plane says so"}`)
			res := callTool(t, r.connect(t, mint(t, deployClaims())), previewTool, map[string]any{"project": "shop"})
			text := textOf(res)
			if !res.IsError || !strings.Contains(text, code+":") || !strings.Contains(text, "the control plane says so") || !strings.Contains(text, deployAdvice[code]) {
				t.Errorf("error=%v %q", res.IsError, text)
			}
		})
	}
}

// A preview made part way through an hour touches 7 * 24 + 1 clock hours and every touched hour is billed,
// so the full 7 days cost "up to" 2.27 (0.01344 * 169), not "about" 2.26 (168 hours).
func TestThePreviewCostSaysTheFullLifetimeIsUpTo169Hours(t *testing.T) {
	const want = "awake or asleep, up to 2.27 for its full 7 days."
	if !strings.Contains(previewCost, want) {
		t.Errorf("previewCost does not say %q: %s", want, previewCost)
	}
	raw, err := os.ReadFile("testdata/preview_cost_notice.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), want) {
		t.Errorf("the fixture does not say %q: %s", want, raw)
	}
}

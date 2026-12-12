package platformmcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// deployOutcome turns a control plane answer into the tool's result, and records on the audit entry who
// the control plane verified and how the call ended. An answer it cannot tie to the caller is refused.
func (e tools) deployOutcome(id identity, t deployTool, a answer, entry *mcpserver.AuditEntry) *sdk.CallToolResult {
	if a.subject != "" {
		entry.Sub = a.subject
	}
	if a.tenant != "" {
		entry.Tenant = mcpserver.Tenant(a.tenant)
	}
	if a.status == http.StatusUnauthorized {
		return failed(id, entry, ErrTokenRefused)
	}
	if a.status >= http.StatusBadRequest {
		return failed(id, entry, deployRefusal(a))
	}
	if err := confirmSubject(id, a.subject); err != nil {
		return failed(id, entry, err)
	}
	if a.status == http.StatusAccepted {
		return approvalResult(t, a)
	}
	return dataResult(a)
}

// failed records err on the audit entry and returns it as the tool's error.
func failed(id identity, entry *mcpserver.AuditEntry, err error) *sdk.CallToolResult {
	recordFailure(id, entry, err)
	return mcpserver.ToolError(err)
}

// dataResult is a successful answer: the control plane's data, as text, and as structured content when it
// is an object.
func dataResult(a answer) *sdk.CallToolResult {
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(a.body, &env) != nil || len(env.Data) == 0 {
		return mcpserver.ToolError(refusal{message: msgUnreadable})
	}
	res := &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(env.Data)}}}
	var object map[string]json.RawMessage
	if json.Unmarshal(env.Data, &object) == nil && object != nil {
		res.StructuredContent = object
	}
	return res
}

// planSummary is what an approval answer says about the plan, beside the plan itself.
type planSummary struct {
	ID          string `json:"id"`
	ApprovalURL string `json:"approvalUrl"`
	ExpiresAt   string `json:"expiresAt"`
}

// approvalAnswer is the 202 body: the plan sits at the top level, beside the error code.
type approvalAnswer struct {
	Plan json.RawMessage `json:"plan"`
}

// approvalStructured is the structured result of a call that waits for a person.
type approvalStructured struct {
	Status      string          `json:"status"`
	ApprovalURL string          `json:"approvalUrl"`
	PlanID      string          `json:"planId"`
	Plan        json.RawMessage `json:"plan"`
}

// approvalResult is a 202 approval_required answer. It is a normal result, not an error: the plan is
// stored and nothing has failed. It tells the agent to show the person the link and call again.
func approvalResult(t deployTool, a answer) *sdk.CallToolResult {
	var body approvalAnswer
	_ = json.Unmarshal(a.body, &body)
	plan := body.Plan
	var sum planSummary
	if json.Unmarshal(plan, &sum) != nil || sum.ID == "" {
		return mcpserver.ToolError(refusal{message: "The account service asked for approval without a plan this server could read. Try again shortly."})
	}
	url := sum.ApprovalURL
	text := approvalText(t.name, sum, url) + "\n\nplan: " + string(plan)
	return &sdk.CallToolResult{
		Content:           []sdk.Content{&sdk.TextContent{Text: text}},
		StructuredContent: approvalStructured{Status: "approval_required", ApprovalURL: url, PlanID: sum.ID, Plan: plan},
	}
}

func approvalText(tool string, sum planSummary, url string) string {
	var b strings.Builder
	b.WriteString("approval_required: this change to production is planned and stored, and has not been applied. A person must approve it in Studio first.\n")
	if url == "" {
		b.WriteString("No link came with the plan: ask the person to open plan " + sum.ID + " in Studio.\n")
	} else {
		b.WriteString("Show the person this link and ask them to approve: " + url + "\n")
	}
	fmt.Fprintf(&b, "When they say they approved, call %s again with %s. The plan expires at %s. Do not call it again before then, and do not try to approve it yourself.", tool, againWith(tool, sum.ID), sum.ExpiresAt)
	return b.String()
}

// againWith is what the agent repeats to apply an approved plan: the plan id for the schema and function
// tools, and for a site tool the same arguments, because the plan is found again from them.
func againWith(tool, planID string) string {
	if slices.Contains(siteToolNames, tool) {
		return "the same arguments (plan " + planID + ")"
	}
	return fmt.Sprintf("plan %q", planID)
}

var siteToolNames = []string{"publish_site", "rollback_site"}

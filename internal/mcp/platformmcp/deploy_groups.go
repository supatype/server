package platformmcp

import "fmt"

// deployGroup is one set of deploy tools, and what the agent is told for each refusal code those tools
// add. A tool group owns its advice, so a code is explained where its tools are.
type deployGroup struct {
	tools  []deployTool
	advice map[string]string
}

// deployGroups are the tool groups, in the order their tools are listed: the schema tools, the function
// tools, the tool that reads any plan, the site tools, the preview tool, the settings tools, then the project tools.
func deployGroups() []deployGroup {
	return []deployGroup{
		{tools: schemaTools(), advice: schemaAdvice},
		{tools: functionTools()},
		{tools: planTools(), advice: planAdvice},
		{tools: siteTools(), advice: siteAdvice},
		{tools: previewTools(), advice: previewAdvice},
		{tools: settingsTools(), advice: settingsAdvice},
		{tools: projectTools(), advice: projectAdvice},
	}
}

// deployTools are the tools, in the order they are listed.
func deployTools() []deployTool {
	var all []deployTool
	for _, g := range deployGroups() {
		all = append(all, g.tools...)
	}
	return all
}

// admissionAdvice is what the agent is told to do next for each refusal any deploy call can meet before a tool's own work begins: the grant, the role, the size, the budget, the audit trail and the arguments.
var admissionAdvice = map[string]string{
	"deploy_not_granted": "This connection was not given permission to change schema or code. Ask the user to reconnect and choose the level that allows it.",
	"no_deploy_role":     "The user's role in this project does not allow this. Ask a project admin to give them access.",
	"too_large":          "The call was too large. Send fewer files in one call.",
	"rate_limited":       "Too many plans or applies in the last hour. Wait before trying again, and tell the user.",
	"audit_unavailable":  "The change could not be recorded, so it was not made. Try again shortly.",
	"validation_error":   "A file, path or argument was refused as sent. Correct it as the message says and call again.",
}

// deployAdvice is what the agent is told to do next for each refusal code the deploy routes make (Phase
// 15.8 contract): every group's advice and the admission's, merged once when the package is loaded. The
// control plane's own message leads; this follows it, or stands alone when there is none.
var deployAdvice map[string]string

func init() {
	merged, err := mergeAdvice(adviceParts()...)
	if err != nil {
		panic("platformmcp: " + err.Error())
	}
	deployAdvice = merged
}

// adviceParts are the advice maps to merge: the admission's, then each group's.
func adviceParts() []map[string]string {
	parts := []map[string]string{admissionAdvice}
	for _, g := range deployGroups() {
		parts = append(parts, g.advice)
	}
	return parts
}

// mergeAdvice joins advice maps into one. A code defined in two of them is refused, because the agent would
// be told one thing or the other by the order the maps were listed in.
func mergeAdvice(parts ...map[string]string) (map[string]string, error) {
	merged := map[string]string{}
	for _, part := range parts {
		for code, advice := range part {
			if _, twice := merged[code]; twice {
				return nil, fmt.Errorf("the refusal code %q has advice defined twice", code)
			}
			merged[code] = advice
		}
	}
	return merged, nil
}

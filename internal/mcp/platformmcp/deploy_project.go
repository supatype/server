package platformmcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// maxProjectName is the longest name create_project sends (MAX_NAME_LENGTH in the cloud repo's
// routes/internal-mcp-project-create.ts).
const maxProjectName = 100

// createProjectInput is a new project. It is the one tool of the deploy set that names no project: the
// control plane's route is an account route.
type createProjectInput struct {
	Name         string `json:"name" jsonschema:"the project's name, 2 to 100 characters"`
	Organisation string `json:"organisation,omitempty" jsonschema:"the id of the organisation to create it in, as list_organizations returns it. Omit when the user connected only one"`
	Region       string `json:"region,omitempty" jsonschema:"where the project's data lives, as list_projects names regions. Omit for the default, and set it only when the person asked for a region"`
	Starter      string `json:"starter,omitempty" jsonschema:"a starter schema by id: blog or shopify. Omit for an empty project"`
}

func createProjectRequest(raw json.RawMessage) (deployRequest, error) {
	var in createProjectInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return deployRequest{}, fmt.Errorf("the arguments are not valid for create_project: %v", err)
	}
	in.Name = strings.TrimSpace(in.Name)
	if n := len([]rune(in.Name)); n < 2 || n > maxProjectName {
		return deployRequest{}, fmt.Errorf("name is required: 2 to %d characters", maxProjectName)
	}
	in.Organisation, in.Region, in.Starter = strings.TrimSpace(in.Organisation), strings.TrimSpace(in.Region), strings.TrimSpace(in.Starter)
	return deployRequest{method: http.MethodPost, path: accountRoutes + "/projects", body: in}, nil
}

// maxAllowedOrigins is the most addresses one allow_origins call sends (MAX_ORIGINS_PER_PLAN in the cloud
// repo's services/cors-origins-plan.ts).
const maxAllowedOrigins = 5

// allowOriginsInput names the project and the addresses. It names no environment: only production is
// taken, where a person approves every change.
type allowOriginsInput struct {
	Project string   `json:"project" jsonschema:"the project, as list_projects returns it: its ref or slug"`
	Origins []string `json:"origins" jsonschema:"1 to 5 exact web addresses, each a scheme and host only, such as https://app.example.com. No path and no wildcard. http is taken only for localhost"`
}

func (in allowOriginsInput) target() onEnvironment {
	return onEnvironment{Project: in.Project, Environment: "production"}
}

type allowOriginsBody struct {
	Origins []string `json:"origins"`
}

func allowOriginsRequest(in allowOriginsInput) (deployRequest, error) {
	if len(in.Origins) == 0 || len(in.Origins) > maxAllowedOrigins {
		return deployRequest{}, fmt.Errorf("origins is required: 1 to %d exact web addresses", maxAllowedOrigins)
	}
	for _, origin := range in.Origins {
		if strings.Contains(origin, "*") {
			return deployRequest{}, errors.New("a wildcard is not allowed: send the exact address of each page that calls the API")
		}
	}
	return deployRequest{method: http.MethodPost, path: "/cors-origins", body: allowOriginsBody{Origins: in.Origins}}, nil
}

// projectTools are the tools that start a project and let the person's app reach it.
func projectTools() []deployTool {
	allow := newDeployTool("allow_origins", "Allow web addresses to call the API",
		"Ask for the person's app to be allowed to call the project's API from a browser. Use it when a browser request is refused by CORS: a project allows only its own site until an address is added. "+
			"Send every address the app is opened at, such as its preview address and its published one, in one call: each call is one approval. "+
			"Nothing changes until a person approves: the first call answers approval_required with an approvalUrl. Show the person the link and the addresses, and call again with the same arguments after they say they approved. The change then takes effect within about 10 seconds. "+
			"When every address is allowed already it answers already_allowed. Never work around CORS with a proxy. A site published to Supatype with publish_site needs no entry.",
		deployHints(false, false), allowOriginsRequest)
	allow.reappliesByArguments = true
	return []deployTool{
		{
			name: "create_project", title: "Create a project",
			description: "Create a project in one of the user's organisations, only when the person asked for a new one: call list_projects first and use a project they have when it fits. " +
				"It works in an organisation on the free plan, within the plan's number of projects. In a paid organisation another project can add to the bill, so it answers create_in_studio with a link for the person to create it. " +
				"The answer gives the ref, the API URL and the Studio link, and the project is still being set up: wait about 30 seconds between calls to get_project until its status is active, usually a few minutes, before planning a schema change. If the status is error, stop and tell the person to open the project in Studio. " +
				"It never returns the database password.",
			hints: deployHints(false, false), input: deploySchema[createProjectInput](), request: createProjectRequest,
		},
		allow,
	}
}

// projectAdvice is what the agent is told to do next for each refusal code only these tools' routes make.
var projectAdvice = map[string]string{
	"create_in_studio":      "Show the person the link and tell them it may cost money. Do not create it another way. When they say it is made, call list_projects.",
	"project_exists":        "Use the project it names, or ask the person for another name. If your own earlier call timed out, this is the project it made.",
	"organisation_required": "Ask the person which organisation to use, then call again with its id.",
	"waiting_for_access":    "Tell the person their Supatype account is waiting for access. They will get an email when it is approved.",
	"free_limit_reached":    "Tell the person they have used their free projects. They can delete one or upgrade in Studio.",
	"project_limit_reached": "Tell the person their plan has no room for another project. They can pause one or upgrade in Studio.",
	"invalid_origin":        "Send only the scheme and host, such as https://app.example.com, one entry for each address.",
	"origins_changed":       "Call allow_origins again with the same addresses. It makes a new plan, which the person must approve again.",
}

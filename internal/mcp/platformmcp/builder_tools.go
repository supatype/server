package platformmcp

import (
	"encoding/json"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// builderKind is how a builder tool behaves: its hints, and whether it builds a plan.
type builderKind int

const (
	builderRead builderKind = iota
	builderWrite
	builderReplace
	// builderPublish packs the working copy and compares it before it answers, and replaces what is live.
	builderPublish
)

// newBuilderTool builds a builder tool from its input type.
func newBuilderTool[In builderInput](name, title, description string, kind builderKind) deployTool {
	return deployTool{
		name: name, title: title, description: description,
		hints: deployHints(kind == builderRead, kind == builderReplace || kind == builderPublish),
		input: deploySchema[In](),
		request: func(raw json.RawMessage) (deployRequest, error) {
			var in In
			if err := json.Unmarshal(raw, &in); err != nil {
				return deployRequest{}, fmt.Errorf("the arguments are not valid for %s: %v", name, err)
			}
			req, err := builderRequest(name, in)
			req.long = kind == builderPublish
			return req, err
		},
	}
}

// startBuildSchema is start_build's input, with the targets limited to the ones there are templates for.
func startBuildSchema() *jsonschema.Schema {
	s := deploySchema[startBuildInput]()
	if prop, ok := s.Properties["target"]; ok {
		for _, target := range builderTargets {
			prop.Enum = append(prop.Enum, target)
		}
	}
	return s
}

func startBuildTool() deployTool {
	t := newBuilderTool[startBuildInput]("start_build", "Start building an app",
		"Start a builder session on a project the person has: a working copy from the target's template, with a live preview. Call it once, and pass the session it answers to the other builder tools. "+
			"Only the person who started a session can use it. The answer gives the session, the preview's address and its state: while the state is starting or unavailable, wait a few seconds before reading files, and do not start a second session.",
		builderWrite)
	t.input = startBuildSchema()
	return t
}

// workspaceTools are the tools on a session's working copy and preview.
func workspaceTools() []deployTool {
	return []deployTool{
		startBuildTool(),
		newBuilderTool[listFilesInput]("list_files", "List files",
			"List the files of the session's working copy, with their sizes. Pass path to list one folder.", builderRead),
		newBuilderTool[readFileInput]("read_file", "Read a file",
			"Read one file of the working copy.", builderRead),
		newBuilderTool[searchFilesInput]("search_files", "Search files",
			"Find the lines of the working copy that contain a text, with their file and line number.", builderRead),
		newBuilderTool[writeFileInput]("write_file", "Write a file",
			"Write one file of the working copy, replacing what it held. The preview changes; nothing is deployed. Never write a secret or a .env file.", builderReplace),
		newBuilderTool[editFileInput]("edit_file", "Edit a file",
			"Replace one piece of text in a file of the working copy. old_text must appear exactly once.", builderReplace),
		newBuilderTool[startCheckInput]("start_check", "Start a check",
			"Start a typecheck, lint or build of the working copy. It answers a check_id at once: call get_check with it until the state is passed or failed.", builderWrite),
		newBuilderTool[getCheckInput]("get_check", "Get a check",
			"Read a check start_check started: running, passed or failed, with its output. While it is running, wait a few seconds before asking again.", builderRead),
		newBuilderTool[previewLogsInput]("get_preview_logs", "Read the preview's logs",
			"Read the last lines the preview's development server wrote, for an error the preview shows.", builderRead),
		newBuilderTool[checkpointInput]("checkpoint", "Save a checkpoint",
			"Save the working copy, the schema and the functions as they are, under a label, so the person can restore them from Studio.", builderWrite),
		newBuilderTool[planPublishInput]("plan_publish", "Publish the working copy",
			"Publish the session's working copy as the project's site. Use publish_site instead for files that are not in a builder session. "+
				"Off production it answers status queued with a build: follow it with get_site_build. "+
				"On production a changed site answers status needs_approval with a plan, and nothing is published: show the person the plan's approvalUrl, and after they say they approved call apply_site_source_plan with the plan's id. You cannot approve it.",
			builderPublish),
	}
}

// configTools are the settings supatype.config.ts holds that no platform tool changes.
func configTools() []deployTool {
	return []deployTool{
		newBuilderTool[schedulesInput]("set_schedules", "Set timed jobs",
			"Replace the environment's timed jobs: every job the environment should have, by name, each with the function it calls, a timeout in milliseconds, and either every (whole seconds) or cron (five fields, UTC). "+
				"An empty object removes them all. Deploy the functions first with deploy_functions.", builderReplace),
		newBuilderTool[rebuildTargetInput]("set_rebuild_target", "Rebuild the site on content changes",
			"Turn on or off rebuilding the hosted site when published content changes.", builderReplace),
		newBuilderTool[studioSettingsInput]("set_studio_settings", "Set live preview and patterns",
			"Set Studio's live preview addresses, block patterns or both for one environment. A key left out keeps its value; an empty one removes it.", builderReplace),
	}
}

// guidanceTools answer from the capability catalog, and record what it does not cover.
func guidanceTools() []deployTool {
	return []deployTool{
		newBuilderTool[listCapabilitiesInput]("list_capabilities", "List capabilities",
			"List what Supatype does itself, what has a recipe and what it does not do. Call it before designing a feature.", builderRead),
		newBuilderTool[getRecipeInput]("get_recipe", "Get a recipe",
			"Read the recipe of one capability, by the key list_capabilities gave it.", builderRead),
		newBuilderTool[searchDocsInput]("search_docs", "Search the documentation",
			"Search Supatype's documentation.", builderRead),
		newBuilderTool[requestCapabilityInput]("request_capability", "Request a missing capability",
			"Record that the person asked for something Supatype cannot do yet, so Supatype hears of it. Tell the person it is not possible today: this asks for it and builds nothing.", builderWrite),
	}
}

// builderTools are the tools of the app builder that the platform MCP did not already have.
func builderTools() []deployTool {
	all := append(workspaceTools(), configTools()...)
	return append(all, guidanceTools()...)
}

// builderResources are what a client may read without calling a tool.
func builderResources() []deployResource {
	return []deployResource{{
		resource: &sdk.Resource{
			URI: "supatype://builder/capabilities", Name: "capabilities", Title: "Capability catalog", MIMEType: "application/json",
			Description: "What Supatype does itself, what has a recipe, and what it does not do.",
		},
		path: builderRoutes + "/catalog",
	}}
}

// builderAdvice is what the agent is told to do next for each refusal code only the builder route makes.
var builderAdvice = map[string]string{
	"builder_not_available": "The app builder is not switched on for this project's organisation. Tell the user; do not build it another way through these tools.",
	"session_not_found":     "No session of the user's has that id on this project. Call start_build to open one.",
	"workspace_unavailable": "The working copy cannot be reached yet. Wait a few seconds and call again.",
}

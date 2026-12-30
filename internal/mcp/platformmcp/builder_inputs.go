package platformmcp

import (
	"errors"
	"slices"
	"strings"
)

// builderTargets are what start_build can build.
var builderTargets = []string{"web", "brochure", "mobile"}

// checkKinds are the checks a working copy can be put through.
var checkKinds = []string{"typecheck", "lint", "build"}

type startBuildArgs struct {
	Target string `json:"target" jsonschema:"what to build: web (a web app), brochure (a site of pages) or mobile"`
	Title  string `json:"title,omitempty" jsonschema:"a short name for the session, shown in Studio"`
}

type startBuildInput struct {
	onEnvironment
	startBuildArgs
}

func (in startBuildInput) builderCall() (builderRef, any, error) {
	var problem error
	if !slices.Contains(builderTargets, in.Target) {
		problem = errors.New("target is required: web, brochure or mobile")
	}
	return inEnvironment(in.onEnvironment, in.startBuildArgs, problem)
}

type listFilesArgs struct {
	Path string `json:"path,omitempty" jsonschema:"a folder of the working copy. Omit for every file"`
}

type listFilesInput struct {
	inSession
	listFilesArgs
}

func (in listFilesInput) builderCall() (builderRef, any, error) {
	return in.call(in.listFilesArgs, nil)
}

type readFileArgs struct {
	Path string `json:"path" jsonschema:"the file's path in the working copy, posix style"`
}

type readFileInput struct {
	inSession
	readFileArgs
}

func (in readFileInput) builderCall() (builderRef, any, error) {
	return in.call(in.readFileArgs, required("path", in.Path))
}

type searchFilesArgs struct {
	Query string `json:"query" jsonschema:"the text to find"`
	Glob  string `json:"glob,omitempty" jsonschema:"only files whose path matches, such as src/**/*.tsx"`
}

type searchFilesInput struct {
	inSession
	searchFilesArgs
}

func (in searchFilesInput) builderCall() (builderRef, any, error) {
	return in.call(in.searchFilesArgs, required("query", in.Query))
}

type writeFileArgs struct {
	Path    string `json:"path" jsonschema:"the file's path in the working copy, posix style"`
	Content string `json:"content" jsonschema:"the whole text of the file"`
}

type writeFileInput struct {
	inSession
	writeFileArgs
}

func (in writeFileInput) builderCall() (builderRef, any, error) {
	return in.call(in.writeFileArgs, required("path", in.Path))
}

// editFileArgs keeps the control plane's names, which are the agent's own tool inputs.
type editFileArgs struct {
	Path    string `json:"path"`
	OldText string `json:"oldText"`
	NewText string `json:"newText"`
}

type editFileInput struct {
	inSession
	Path    string `json:"path" jsonschema:"the file's path in the working copy, posix style"`
	OldText string `json:"old_text" jsonschema:"the text to replace, exactly as the file has it, once"`
	NewText string `json:"new_text" jsonschema:"what to put in its place"`
}

func (in editFileInput) builderCall() (builderRef, any, error) {
	problem := required("path", in.Path)
	if problem == nil && in.OldText == "" {
		problem = errors.New("old_text is required")
	}
	return in.call(editFileArgs{Path: in.Path, OldText: in.OldText, NewText: in.NewText}, problem)
}

type startCheckArgs struct {
	Kind string `json:"kind" jsonschema:"typecheck, lint or build"`
}

type startCheckInput struct {
	inSession
	startCheckArgs
}

func (in startCheckInput) builderCall() (builderRef, any, error) {
	var problem error
	if !slices.Contains(checkKinds, in.Kind) {
		problem = errors.New("kind must be typecheck, lint or build")
	}
	return in.call(in.startCheckArgs, problem)
}

type getCheckInput struct {
	inSession
	CheckID string `json:"check_id" jsonschema:"the id start_check returned"`
}

func (in getCheckInput) builderCall() (builderRef, any, error) {
	input := struct {
		CheckID string `json:"checkId"`
	}{in.CheckID}
	return in.call(input, required("check_id", in.CheckID))
}

type previewLogsArgs struct {
	Lines int `json:"lines,omitempty" jsonschema:"how many of the last lines to read"`
}

type previewLogsInput struct {
	inSession
	previewLogsArgs
}

func (in previewLogsInput) builderCall() (builderRef, any, error) {
	var problem error
	if in.Lines < 0 {
		problem = errors.New("lines must be 1 or more, or left out")
	}
	return in.call(in.previewLogsArgs, problem)
}

type checkpointArgs struct {
	Label string `json:"label" jsonschema:"what this point is, in a few words"`
}

type checkpointInput struct {
	inSession
	checkpointArgs
}

func (in checkpointInput) builderCall() (builderRef, any, error) {
	return in.call(in.checkpointArgs, required("label", in.Label))
}

type planPublishInput struct{ inSession }

func (in planPublishInput) builderCall() (builderRef, any, error) {
	return in.call(struct{}{}, nil)
}

// scheduleEntry is one timed job, as supatype.config.ts writes it.
type scheduleEntry struct {
	Function string `json:"function" jsonschema:"the deployed function the job calls"`
	Timeout  int    `json:"timeout" jsonschema:"milliseconds the call may take"`
	Every    int    `json:"every,omitempty" jsonschema:"whole seconds between calls. Send this or cron"`
	Cron     string `json:"cron,omitempty" jsonschema:"five cron fields, UTC. Send this or every"`
}

type schedulesArgs struct {
	Schedules map[string]scheduleEntry `json:"schedules" jsonschema:"every job by name. An empty object removes them all"`
}

type schedulesInput struct {
	onEnvironment
	schedulesArgs
}

func (in schedulesInput) builderCall() (builderRef, any, error) {
	var problem error
	// A missing map must not reach the control plane as an empty one, which clears every job.
	if in.Schedules == nil {
		problem = errors.New("schedules is required: send every job, or an empty object to remove them all")
	}
	return inEnvironment(in.onEnvironment, in.schedulesArgs, problem)
}

type rebuildTargetArgs struct {
	Enabled bool `json:"enabled" jsonschema:"true to rebuild the hosted site when published content changes"`
}

type rebuildTargetInput struct {
	onEnvironment
	rebuildTargetArgs
}

func (in rebuildTargetInput) builderCall() (builderRef, any, error) {
	return inEnvironment(in.onEnvironment, in.rebuildTargetArgs, nil)
}

type previewAddress struct {
	URL        string `json:"url,omitempty" jsonschema:"a path on the site starting with one slash, or an http(s) address"`
	URLPattern string `json:"urlPattern,omitempty" jsonschema:"the address of one record, such as /posts/{slug}"`
}

type patternBlock struct {
	Type string         `json:"type" jsonschema:"the block's type"`
	Data map[string]any `json:"data" jsonschema:"the block's starting content"`
}

type blockPattern struct {
	Name        string         `json:"name"`
	Label       string         `json:"label"`
	Description string         `json:"description,omitempty"`
	Fields      []string       `json:"fields,omitempty" jsonschema:"the block fields the pattern is offered in"`
	Blocks      []patternBlock `json:"blocks"`
}

// studioSettingsArgs omits only what was not sent: an empty value removes the setting.
type studioSettingsArgs struct {
	LivePreview map[string]previewAddress `json:"livePreview,omitzero" jsonschema:"live preview address by model name"`
	Patterns    []blockPattern            `json:"patterns,omitzero" jsonschema:"the whole list of block patterns"`
}

type studioSettingsInput struct {
	onEnvironment
	studioSettingsArgs
}

func (in studioSettingsInput) builderCall() (builderRef, any, error) {
	var problem error
	if in.LivePreview == nil && in.Patterns == nil {
		problem = errors.New("send livePreview, patterns or both")
	}
	return inEnvironment(in.onEnvironment, in.studioSettingsArgs, problem)
}

type listCapabilitiesInput struct{ inProject }

func (in listCapabilitiesInput) builderCall() (builderRef, any, error) {
	return in.call(struct{}{}, nil)
}

type getRecipeArgs struct {
	Key string `json:"key" jsonschema:"the capability's key"`
}

type getRecipeInput struct {
	inProject
	getRecipeArgs
}

func (in getRecipeInput) builderCall() (builderRef, any, error) {
	return in.call(in.getRecipeArgs, required("key", in.Key))
}

type searchDocsArgs struct {
	Query string `json:"query" jsonschema:"what to look for"`
}

type searchDocsInput struct {
	inProject
	searchDocsArgs
}

func (in searchDocsInput) builderCall() (builderRef, any, error) {
	return in.call(in.searchDocsArgs, required("query", in.Query))
}

type requestCapabilityArgs struct {
	Capability  string `json:"capability" jsonschema:"a short name for what is missing"`
	Description string `json:"description" jsonschema:"what the person wanted it to do, without personal data"`
}

type requestCapabilityInput struct {
	inProject
	requestCapabilityArgs
}

func (in requestCapabilityInput) builderCall() (builderRef, any, error) {
	problem := required("capability", strings.TrimSpace(in.Capability))
	if problem == nil {
		problem = required("description", in.Description)
	}
	return in.call(in.requestCapabilityArgs, problem)
}

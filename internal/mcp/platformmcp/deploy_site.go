package platformmcp

import (
	"errors"
	"net/http"
	"strings"
)

// maxSiteStageRequest is the most a stage_site_files call sends. A call carries up to 4 MiB of files, which
// base64 grows by a third, so it may be larger than a schema or function call. It stays under the request
// limit of a token that may deploy.
const maxSiteStageRequest = 7 << 20

// siteRules is what the site tools tell the agent about the rules the control plane holds it to.
const siteRules = " A deployed site is public to anyone with its address: never send .env files, keys or secrets, and nothing that is not meant to be seen. " +
	"Send finished files only (HTML, CSS, JavaScript, images): there is no build step, and content types come from the file extension. " +
	"A site over 20 MiB or 2,000 files, or a file over 3 MiB, cannot be sent here: tell the person to deploy it from the CLI. " +
	"Publishing to production waits for a person to approve it in Studio: when a call answers approval_required, show the person the approvalUrl, " +
	"and call again with the same arguments after they say they approved."

// siteFile is one file of a site as an agent sends it. The control plane hashes it and works out its type.
type siteFile struct {
	Path     string `json:"path" jsonschema:"the file's path under the site root, posix style and relative, such as index.html or assets/app.css"`
	Content  string `json:"content" jsonschema:"the file's content: its text, or base64 when encoding is base64"`
	Encoding string `json:"encoding,omitempty" jsonschema:"utf8 (the default) or base64, for a binary file such as an image"`
}

// stageSiteBody is what stage_site_files sends: the stage route's body.
type stageSiteBody struct {
	Draft  string     `json:"draft,omitempty" jsonschema:"the draft id an earlier call returned, to add to that draft. Leave it out to open a new draft"`
	Base   string     `json:"base,omitempty" jsonschema:"live (the default) starts a new draft from the files now live in this environment, empty from nothing. Ignored when draft is given"`
	Files  []siteFile `json:"files,omitempty" jsonschema:"files to add or replace, at most 300 and 4 MiB of content a call"`
	Remove []string   `json:"remove,omitempty" jsonschema:"paths of files to remove from the draft"`
	Spa    *bool      `json:"spa,omitempty" jsonschema:"true to serve index.html for paths that match no file, as a single page app needs"`
}

type stageSiteInput struct {
	onEnvironment
	stageSiteBody
}

// publishSiteBody names the draft to make live.
type publishSiteBody struct {
	Draft string `json:"draft" jsonschema:"the draft id stage_site_files returned"`
}

type publishSiteInput struct {
	onEnvironment
	publishSiteBody
}

// rollbackSiteBody names the deployment to go back to, when it is not the previous one.
type rollbackSiteBody struct {
	To string `json:"to,omitempty" jsonschema:"the deployment id to go back to. Leave it out to go back to the previous one"`
}

type rollbackSiteInput struct {
	onEnvironment
	rollbackSiteBody
}

func stageSiteRequest(in stageSiteInput) (deployRequest, error) {
	if len(in.Files) == 0 && len(in.Remove) == 0 && in.Spa == nil {
		return deployRequest{}, errors.New("files is required: send the files to add, or remove to take files out of the draft")
	}
	if in.Base != "" && in.Base != "live" && in.Base != "empty" {
		return deployRequest{}, errors.New("base must be live or empty")
	}
	if err := siteIDOf("draft", in.Draft, false); err != nil {
		return deployRequest{}, err
	}
	if err := siteFilesOf(in.Files); err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodPost, path: "/site/stage", body: in.stageSiteBody, maxBody: maxSiteStageRequest}, nil
}

func publishSiteRequest(in publishSiteInput) (deployRequest, error) {
	if err := siteIDOf("draft", in.Draft, true); err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodPost, path: "/site/publish", body: in.publishSiteBody}, nil
}

func rollbackSiteRequest(in rollbackSiteInput) (deployRequest, error) {
	if err := siteIDOf("to", in.To, false); err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodPost, path: "/site/rollback", body: in.rollbackSiteBody}, nil
}

// siteIDOf refuses an id that is not plain, before it is sent. The control plane checks that it names a
// draft or deployment of this project and environment.
func siteIDOf(name, id string, required bool) error {
	if id == "" && !required {
		return nil
	}
	if !plainIdentifier.MatchString(id) {
		return errors.New(name + " is required: the id that stage_site_files returned")
	}
	return nil
}

// siteFilesOf refuses what is wrong with a file before anything is sent. The control plane checks the
// path rules itself, and the encoding and content again.
func siteFilesOf(files []siteFile) error {
	for _, f := range files {
		if strings.TrimSpace(f.Path) == "" {
			return errors.New("every file needs a path under the site root")
		}
		if f.Encoding != "" && f.Encoding != "utf8" && f.Encoding != "base64" {
			return errors.New("encoding of " + f.Path + " must be utf8 or base64")
		}
	}
	return nil
}

// siteTools are the static site tools and the Cloud build tools, listed after the schema and function tools.
func siteTools() []deployTool {
	tools := []deployTool{
		newDeployTool("stage_site_files", "Stage site files",
			"Add finished static files to a draft of an environment's site, which is not live until publish_site. Without a draft it opens one from the files now live (or from nothing with base empty); with the draft id an earlier call returned it adds to that draft, so a larger site is sent over several calls. The server hashes every file and picks content types from the extensions. A draft expires an hour after the last call."+siteRules,
			deployHints(false, false), stageSiteRequest),
		reappliedByArguments(newDeployTool("publish_site", "Publish a site draft",
			"Make a staged draft the live site of one environment, replacing the files that are live. Preview and staging go live at once; production answers approval_required until a person has approved exactly these files in Studio, then call again with the same draft. A draft changed since the plan was made needs a new approval. The environment's previous site is kept for rollback_site."+siteRules,
			deployHints(false, true), publishSiteRequest)),
		reappliedByArguments(newDeployTool("rollback_site", "Roll back a site",
			"Go back to the previous live site of one environment, or to a deployment named by id. This replaces the files that are live. Preview and staging roll back at once; production answers approval_required until a person approves it in Studio."+siteRules,
			deployHints(false, true), rollbackSiteRequest)),
	}
	return append(tools, siteSourceTools()...)
}

// siteAdvice is what the agent is told to do next for each refusal code only the site tools meet: a draft, its files, the deployments it goes between, the site source and its builds.
var siteAdvice = map[string]string{
	"draft_expired":         "This draft has expired. Stage the files again to open a new draft.",
	"draft_changed":         "The draft changed after the plan was made. Call publish_site again to make a new plan, and ask for approval again if it is production.",
	"not_a_draft":           "That id is not an open draft. It may be published already: stage the files again for a new draft.",
	"not_publishable":       "That deployment cannot be used as it is now. Stage the files again and publish the new draft.",
	"blobs_missing":         "Some stored files are gone. Stage the draft's files again.",
	"precompressed_refused": "A file ending .br or .gz cannot be sent here: it would be served in place of the file without that ending. Send the plain file; the site is compressed for the visitor.",
	"precompressed_sibling": "A file you changed has a .br or .gz file beside it that visitors would be sent instead. Call stage_site_files with the draft id and remove listing those files, then call publish_site again.",
	"invalid_path":          "A file path was refused: use relative paths under the site root, with no .. segments and no .env files.",
	"site_file_too_large":   "A file is over 3 MiB. Ask the user to deploy this site from the CLI.",
	"site_too_large":        "The site is over 20 MiB or the tier's limit. Ask the user to deploy it from the CLI.",
	"site_too_many_files":   "The site has more than 2,000 files or the tier's limit. Ask the user to deploy it from the CLI.",
	"already_live":          "That deployment is already the live site.",
	"not_finalized":         "That deployment never went live, so it cannot be rolled back to.",
	"no_previous":           "There is no earlier site of this environment to go back to.",
	"pointer_not_pushed":    "The new site is recorded but is not serving yet. Call again with the same arguments to retry.",
	"retry":                 "A stored file was cleaned up while the call ran. Send the same call again.",
	"too_many_drafts":       "This environment already has 3 open drafts. Publish one of them, or call stage_site_files with a draft id to add to one; an unpublished draft expires an hour after its last call.",
	"source_missing":        "The staged source is gone. Call stage_site_source again, starting from base empty if the stored source cannot be read.",
	"invalid_source":        "The source was refused: check that paths are relative POSIX with no .. segments, .env files, node_modules or .git, and stay within 20 MiB and 2,000 files, then stage it again.",
	"source_file_too_large": "A source file is over 3 MiB. Split it or deploy the source from the CLI.",
	"no_source":             "This environment has no stored site source yet. Call stage_site_source first, then rebuild_site.",
	"source_changed":        "The stored source moved since this call was made. Call rebuild_site again without sourceSha256 to build the latest source.",
	"source_approved":       "This source is approved already. Call rebuild_site again to start its build.",
	"secrets_changed":       "The build secret names changed after this plan was made. Call rebuild_site again to make a new plan.",
	"builds_not_available":  "Cloud builds are not enabled on this deployment yet. Tell the user and stop.",
}

// reappliedByArguments marks a tool that applies an approved plan when it is called again with the same
// arguments, which is how the agent is told to call it again.
func reappliedByArguments(t deployTool) deployTool {
	t.reappliesByArguments = true
	return t
}

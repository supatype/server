package platformmcp

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxSiteSourceStageRequest is the most a stage_site_source call sends. A call carries up to 4 MiB of
// source, which base64 grows by a third, plus the paths and build settings around it. It matches the
// control plane's SITE_SOURCE_STAGE_MAX_BODY_BYTES.
const maxSiteSourceStageRequest = 7 << 20

// maxBuildSettingText is the most a build setting or a path may hold, as the control plane reads it.
const maxBuildSettingText = 256

// maxListedSiteBuilds is the most builds one list_site_builds call returns.
const maxListedSiteBuilds = 50

// siteSourceRules is what the site source and build tools tell the agent about the rules the control
// plane holds it to.
const siteSourceRules = " A deployed site is public to anyone with its address: never send .env files, keys, secrets or anything that is not meant to be seen. " +
	"Send only the project's own source files, never node_modules, .git or build outputs; the source is built in Cloud with the environment's build settings and build secrets. " +
	"For a site that needs a local toolchain, or one over the source limits (20 MiB, 2,000 files or 3 MiB a file), use the CLI. " +
	"A source change to production waits for a person to approve it in Studio: when a call answers approval_required, show the person the approvalUrl, " +
	"and call rebuild_site again with the same arguments after they say they approved."

// siteBuildSettings are how Cloud runs the stored site source, so it need not read supatype.config.ts.
type siteBuildSettings struct {
	Framework       *string `json:"framework,omitempty" jsonschema:"the framework detected for the site, such as astro, next, vite or sveltekit"`
	PackageManager  *string `json:"packageManager,omitempty" jsonschema:"pnpm, npm, yarn or bun"`
	BuildCommand    *string `json:"buildCommand,omitempty" jsonschema:"the command that builds the site, such as astro build"`
	OutputDirectory *string `json:"outputDirectory,omitempty" jsonschema:"the folder the build writes the finished site to, such as dist"`
	Directory       *string `json:"directory,omitempty" jsonschema:"the app's folder in the source, when it is not the root"`
	Spa             *bool   `json:"spa,omitempty" jsonschema:"true to serve index.html for paths that match no file, as a single page app needs"`
}

// stageSiteSourceBody is what stage_site_source sends: the source stage route's body.
type stageSiteSourceBody struct {
	Base   string             `json:"base,omitempty" jsonschema:"stored (the default) patches the source now stored; empty starts from no files"`
	Files  []siteFile         `json:"files,omitempty" jsonschema:"source files to add or replace, at most 300 and 4 MiB of content a call"`
	Remove []string           `json:"remove,omitempty" jsonschema:"paths of source files to remove from the stored source"`
	Build  *siteBuildSettings `json:"build,omitempty" jsonschema:"build settings to merge over the stored ones, so Cloud can build without reading supatype.config.ts"`
}

type stageSiteSourceInput struct {
	onEnvironment
	stageSiteSourceBody
}

// rebuildSiteBody asks for the stored source to be built, optionally naming the exact source hash.
type rebuildSiteBody struct {
	SourceSha256 *string `json:"sourceSha256,omitempty" jsonschema:"the exact source sha256 that stage_site_source returned. Leave it out to build the latest stored source"`
}

type rebuildSiteInput struct {
	onEnvironment
	rebuildSiteBody
}

// getSiteSourceInput asks for the stored source metadata of one environment.
type getSiteSourceInput struct {
	onEnvironment
	Files bool `json:"files,omitempty" jsonschema:"true to include the stored source's file paths and sizes, never their contents"`
}

// sitePlanRef names a stored site_source plan by its id.
type sitePlanRef struct {
	Plan string `json:"plan" jsonschema:"the site_source plan id a production rebuild returned"`
}

type applySiteSourcePlanInput struct {
	onEnvironment
	sitePlanRef
}

// listSiteBuildsInput narrows the builds list_site_builds returns.
type listSiteBuildsInput struct {
	onEnvironment
	Limit int `json:"limit,omitempty" jsonschema:"how many builds to return, newest first: 1 to 50. Omit for 20"`
}

// getSiteBuildInput names one build to read.
type getSiteBuildInput struct {
	onEnvironment
	ID string `json:"id" jsonschema:"the build id that rebuild_site returned"`
}

// sourceSha256Pattern is a lowercase hex SHA-256, as stage_site_source returns it.
var sourceSha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func stageSiteSourceRequest(in stageSiteSourceInput) (deployRequest, error) {
	if in.Base != "" && in.Base != "stored" && in.Base != "empty" {
		return deployRequest{}, errors.New("base must be stored or empty")
	}
	if err := siteFilesOf(in.Files); err != nil {
		return deployRequest{}, err
	}
	if err := siteRemovedPathsOf(in.Remove); err != nil {
		return deployRequest{}, err
	}
	if err := siteBuildSettingsOf(in.Build); err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodPost, path: "/site/source/stage", body: in.stageSiteSourceBody, maxBody: maxSiteSourceStageRequest}, nil
}

func rebuildSiteRequest(in rebuildSiteInput) (deployRequest, error) {
	if in.SourceSha256 != nil && !sourceSha256Pattern.MatchString(*in.SourceSha256) {
		return deployRequest{}, errors.New("sourceSha256 must be the 64-character lowercase hex sha256 that stage_site_source returned")
	}
	return deployRequest{method: http.MethodPost, path: "/site/rebuild", body: in.rebuildSiteBody}, nil
}

func getSiteSourceRequest(in getSiteSourceInput) (deployRequest, error) {
	var query url.Values
	if in.Files {
		query = url.Values{"files": {"true"}}
	}
	return deployRequest{method: http.MethodGet, path: "/site/source", query: query}, nil
}

func applySiteSourcePlanRequest(in applySiteSourcePlanInput) (deployRequest, error) {
	if err := siteSourcePlanIDOf(in.Plan); err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodPost, path: "/site/source/apply", body: in.sitePlanRef}, nil
}

func listSiteBuildsRequest(in listSiteBuildsInput) (deployRequest, error) {
	if in.Limit < 0 || in.Limit > maxListedSiteBuilds {
		return deployRequest{}, errors.New("limit must be from 1 to 50, or left out for 20")
	}
	query := url.Values{}
	if in.Limit > 0 {
		query.Set("limit", strconv.Itoa(in.Limit))
	}
	return deployRequest{method: http.MethodGet, path: "/site/builds", query: query}, nil
}

func getSiteBuildRequest(in getSiteBuildInput) (deployRequest, error) {
	if err := siteBuildIDOf(in.ID); err != nil {
		return deployRequest{}, err
	}
	return deployRequest{method: http.MethodGet, path: "/site/builds/" + url.PathEscape(in.ID)}, nil
}

// siteRemovedPathsOf refuses an empty path before the call is sent.
func siteRemovedPathsOf(paths []string) error {
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			return errors.New("every path in remove needs a file path under the source root")
		}
	}
	return nil
}

type buildSettingText struct {
	name  string
	value *string
}

// siteBuildSettingsOf refuses build settings the control plane would refuse, before anything is sent.
func siteBuildSettingsOf(b *siteBuildSettings) error {
	if b == nil {
		return nil
	}
	fields := []buildSettingText{
		{"framework", b.Framework}, {"packageManager", b.PackageManager}, {"buildCommand", b.BuildCommand},
		{"outputDirectory", b.OutputDirectory}, {"directory", b.Directory},
	}
	for _, field := range fields {
		if err := buildSettingTextOf(field.name, field.value); err != nil {
			return err
		}
	}
	if b.PackageManager != nil && !slices.Contains([]string{"pnpm", "npm", "yarn", "bun"}, *b.PackageManager) {
		return errors.New("build.packageManager must be pnpm, npm, yarn or bun")
	}
	return nil
}

func buildSettingTextOf(name string, value *string) error {
	if value == nil {
		return nil
	}
	if strings.TrimSpace(*value) == "" || utf8.RuneCountInString(*value) > maxBuildSettingText || hasControlChar(*value) {
		return errors.New("build." + name + " must be a non-empty string of at most 256 characters")
	}
	return nil
}

func hasControlChar(text string) bool {
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func siteSourcePlanIDOf(id string) error {
	if !plainIdentifier.MatchString(id) {
		return errors.New("plan is required: the site_source plan id a production rebuild returned")
	}
	return nil
}

func siteBuildIDOf(id string) error {
	if !plainIdentifier.MatchString(id) {
		return errors.New("id is required: the build id that rebuild_site returned")
	}
	return nil
}

// siteSourceTools are the Cloud build tools: staging the stored site source, rebuilding it, and reading
// the source metadata and builds back.
func siteSourceTools() []deployTool {
	return []deployTool{
		newDeployTool("stage_site_source", "Stage site source",
			"Replace or patch the stored site source an environment builds from: send source files and paths to remove, starting from the stored source (or from nothing with base empty), with optional build settings. Production stores the source pending approval; preview and staging approve it at once. Nothing is built or published until rebuild_site."+siteSourceRules,
			deployHints(false, false), stageSiteSourceRequest),
		reappliedByArguments(newDeployTool("rebuild_site", "Rebuild a site",
			"Start a Cloud build from the environment's stored site source, optionally naming the exact sourceSha256. A newer source supersedes a running build of older source, and a trigger while one runs coalesces into the queued build. The answer carries the buildId, status and sourceSha256; read it again with get_site_build or list_site_builds. Preview and staging enqueue at once; production with an unapproved source answers approval_required until a person approves it in Studio, then call rebuild_site again with the same arguments."+siteSourceRules,
			deployHints(false, false), rebuildSiteRequest)),
		newDeployTool("get_site_source", "Get site source",
			"Get the stored site source metadata of one environment: the latest and approved source sha256, whether the latest waits for approval, file count, size, lockfile and build settings. With files true it also lists the stored file paths and sizes, never their contents."+siteSourceRules,
			deployHints(true, false), getSiteSourceRequest),
		newDeployTool("list_site_builds", "List site builds",
			"List an environment's recent site builds, newest first: each build's id, status (queued, running, succeeded, failed, cancelled or superseded), source hash, trigger, timings and linked deployment."+siteSourceRules,
			deployHints(true, false), listSiteBuildsRequest),
		newDeployTool("get_site_build", "Get a site build",
			"Get one site build by id, with its status, source hash, timings, exit code, log tail and linked deployment. Use it to follow a build that rebuild_site queued."+siteSourceRules,
			deployHints(true, false), getSiteBuildRequest),
		newDeployTool("apply_site_source_plan", "Apply a site source plan",
			"Apply an approved site_source plan by id: promote the staged production source to approved and enqueue its build. Call rebuild_site again with the same arguments instead when the plan is still pending approval."+siteSourceRules,
			deployHints(false, true), applySiteSourcePlanRequest),
	}
}

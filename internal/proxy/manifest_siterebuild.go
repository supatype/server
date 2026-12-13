package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
)

// siteAll is how a manifest and a rebuild row spell "every site".
const siteAll = "all"

// SiteSelector names the sites a model rebuilds: every site, or a list of site names once a project
// has several. On the wire it is the string "all" or an array of names.
type SiteSelector struct {
	All   bool
	Names []string
}

// AllSites selects every site.
func AllSites() SiteSelector { return SiteSelector{All: true} }

// MarshalJSON writes "all" or the list of names.
func (s SiteSelector) MarshalJSON() ([]byte, error) {
	if s.All {
		return json.Marshal(siteAll)
	}
	names := s.Names
	if names == nil {
		names = []string{}
	}
	return json.Marshal(names)
}

// UnmarshalJSON reads "all" or an array of names. Any other string, or an empty array, is refused.
func (s *SiteSelector) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '"' {
		var word string
		if err := json.Unmarshal(data, &word); err != nil {
			return err
		}
		if word != siteAll {
			return errors.New(`sites must be "all" or a list of site names`)
		}
		*s = AllSites()
		return nil
	}
	var names []string
	if err := json.Unmarshal(data, &names); err != nil {
		return errors.New(`sites must be "all" or a list of site names`)
	}
	if len(names) == 0 {
		return errors.New("a list of sites must name at least one site")
	}
	*s = SiteSelector{Names: names}
	return nil
}

// Union is every site either selector names.
func (s SiteSelector) Union(other SiteSelector) SiteSelector {
	if s.All || other.All {
		return AllSites()
	}
	merged := slices.Concat(s.Names, other.Names)
	slices.Sort(merged)
	return SiteSelector{Names: slices.Compact(merged)}
}

// TableSiteRebuild is what one watched table does to the project's static sites, written by
// `supatype push` from a model's `site` option. See RouteManifest.SiteRebuild.
type TableSiteRebuild struct {
	// Model is the model's name, which the rebuild request reports its changes under.
	Model string `json:"model"`
	// Sites is the sites a committed change on this table rebuilds.
	Sites SiteSelector `json:"sites"`
	// VisibleAt is the column that makes a row visible by time, such as published_at. The server
	// reads its next future value and rebuilds at that moment. Empty means none.
	VisibleAt string `json:"visibleAt,omitempty"`
}

// EnvRef names an environment variable a secret is read from. The value never travels in a manifest.
type EnvRef struct {
	Env string `json:"env"`
}

// Kinds of rebuild target.
const (
	SiteRebuildGitHub  = "github"
	SiteRebuildWebhook = "webhook"
)

// SiteRebuildTarget is where a rebuild request goes, written by `supatype push` from
// build.rebuild.target in the project config. Only secret names are here, never values.
type SiteRebuildTarget struct {
	Kind string `json:"kind"`
	// Repo is owner/name, for a GitHub target.
	Repo string `json:"repo,omitempty"`
	// Event is the repository_dispatch event type, for a GitHub target. Empty means supatype-content.
	Event string `json:"event,omitempty"`
	// Token is the fine-grained GitHub token's secret name.
	Token *EnvRef `json:"token,omitempty"`
	// URL is the https address a webhook target receives the request at.
	URL string `json:"url,omitempty"`
	// Secret is the Standard Webhooks secret's name (whsec_<base64>), for a webhook target.
	Secret *EnvRef `json:"secret,omitempty"`
}

func cloneSiteRebuild(in map[string]TableSiteRebuild) map[string]TableSiteRebuild {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]TableSiteRebuild, len(in))
	for table, t := range in {
		t.Sites.Names = slices.Clone(t.Sites.Names)
		out[table] = t
	}
	return out
}

func cloneSiteRebuildTarget(t *SiteRebuildTarget) *SiteRebuildTarget {
	if t == nil {
		return nil
	}
	c := *t
	if t.Token != nil {
		token := *t.Token
		c.Token = &token
	}
	if t.Secret != nil {
		secret := *t.Secret
		c.Secret = &secret
	}
	return &c
}

// mergeSiteRebuild takes the overlay's map and target wholesale, each on its own: a model that no
// longer rebuilds has to stop at once, and a per-key merge would keep it. An overlay that says
// nothing (nil) leaves the base alone; an empty one clears it.
func mergeSiteRebuild(base, overlay *RouteManifest) {
	if overlay.SiteRebuild != nil {
		base.SiteRebuild = cloneSiteRebuild(overlay.SiteRebuild)
	}
	if overlay.SiteRebuildTarget != nil {
		base.SiteRebuildTarget = cloneSiteRebuildTarget(overlay.SiteRebuildTarget)
	}
}

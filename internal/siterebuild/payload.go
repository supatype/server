package siterebuild

import (
	"encoding/json"
	"time"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/proxy"
)

// ReasonTest is the reason on the request the test route sends. It is never stored.
const ReasonTest = "test"

// Payload is the common body of a rebuild request: nine top-level keys, under GitHub's limit of ten
// for client_payload. Counts only, never a row id or a value.
type Payload struct {
	RebuildID     string                        `json:"rebuildId"`
	Project       string                        `json:"project"`
	Environment   string                        `json:"environment"`
	Reason        string                        `json:"reason"`
	Sites         proxy.SiteSelector            `json:"sites"`
	Changes       map[string]changelog.OpCounts `json:"changes"`
	Scheduled     int                           `json:"scheduled"`
	FirstChangeAt string                        `json:"firstChangeAt"`
	LastChangeAt  string                        `json:"lastChangeAt"`
}

// PayloadFor is the body for a stored row. On Cloud the control plane overwrites project and
// environment from the tenant id.
func PayloadFor(row *Row, project, environment string) []byte {
	changes := row.Changes
	if changes == nil {
		changes = map[string]changelog.OpCounts{}
	}
	// Strings, counts and lists of names always marshal, so there is no error to return.
	body, _ := json.Marshal(Payload{
		RebuildID:     row.ID,
		Project:       project,
		Environment:   environment,
		Reason:        row.Reason,
		Sites:         row.Sites,
		Changes:       changes,
		Scheduled:     row.Scheduled,
		FirstChangeAt: stamp(row.FirstChangeAt),
		LastChangeAt:  stamp(row.LastChangeAt),
	})
	return body
}

// TestPayloadFor is the body of a test request: no changes, reason "test", and the id it is sent under.
func TestPayloadFor(id, project, environment string, now time.Time) []byte {
	return PayloadFor(&Row{ID: id, Reason: ReasonTest, Sites: proxy.AllSites(), FirstChangeAt: now, LastChangeAt: now}, project, environment)
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

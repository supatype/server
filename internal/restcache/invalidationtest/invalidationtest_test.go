package invalidationtest

import (
	"testing"

	"github.com/supatype/server/internal/restcache"
	"github.com/supatype/server/internal/tablefeed"
)

// Each stand-in is what the cache's tests use in place of the tracker, so each must satisfy the interface
// the cache takes.
var (
	_ restcache.Invalidation = Static{}
	_ restcache.Invalidation = Down{}
	_ restcache.Invalidation = (*Recording)(nil)
)

func TestStaticNeverChangesAndNeverBypasses(t *testing.T) {
	a, reasonA := Static{}.Dependencies("public", tablefeed.Read{Table: "company"})
	b, reasonB := Static{}.Dependencies("app", tablefeed.Read{Table: "job_post"})
	if a != "static" || a != b || reasonA != "" || reasonB != "" {
		t.Errorf("got (%q, %q) and (%q, %q), want the same part and no reason for any read", a, reasonA, b, reasonB)
	}
}

func TestDownBypassesWithItsReason(t *testing.T) {
	part, reason := Down{Reason: "invalidation_feed_down"}.Dependencies("public", tablefeed.Read{Table: "company"})
	if part != "" || reason != "invalidation_feed_down" {
		t.Errorf("got (%q, %q), want no part and the reason it was given", part, reason)
	}
}

func TestRecordingKeepsTheLastCallAndAnswersWithItsPart(t *testing.T) {
	r := &Recording{Part: "p1"}
	read := tablefeed.Read{Table: "job_post", Embeds: []tablefeed.Embed{{Parent: "job_post", Table: "company"}}}
	part, reason := r.Dependencies("app", read)
	if part != "p1" || reason != "" {
		t.Errorf("got (%q, %q), want its part and no reason", part, reason)
	}
	if r.Schema != "app" || r.Read.Table != "job_post" || len(r.Read.Embeds) != 1 {
		t.Errorf("recorded schema %q read %+v, want what the cache asked", r.Schema, r.Read)
	}
	r.Dependencies("public", tablefeed.Read{Table: "company"})
	if r.Schema != "public" || r.Read.Table != "company" {
		t.Errorf("recorded %q %+v, want the latest call to replace the earlier", r.Schema, r.Read)
	}
}

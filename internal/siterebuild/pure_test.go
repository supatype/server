package siterebuild

import (
	"errors"
	"reflect"
	"testing"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/proxy"
)

func TestParseLSNRefusesWhatIsNotTwoHexWords(t *testing.T) {
	for _, bad := range []string{"", "16B3748", "zz/1", "1/zz", "1ffffffff/0"} {
		if _, err := changelog.ParseLSN(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestAServiceWithNoManifestWatchesNothingInThePublicSchema(t *testing.T) {
	s := New(Deps{})
	if s.manifest() == nil || s.schema() != "public" || len(s.Watching()) != 0 {
		t.Errorf("manifest %v schema %q", s.manifest(), s.schema())
	}
	if s.deps.Now == nil || s.deps.Tick != DefaultTick {
		t.Error("the clock and the tick take their defaults")
	}
	named := New(Deps{Manifest: func() *proxy.RouteManifest { return &proxy.RouteManifest{Schema: "app"} }})
	if named.schema() != "app" {
		t.Errorf("schema %q", named.schema())
	}
}

func TestWrapKeepsTheCauseAndPassesNilThrough(t *testing.T) {
	if wrap("x", nil) != nil {
		t.Error("nil stays nil")
	}
	if err := wrap("fold", errBoom); !errors.Is(err, errBoom) {
		t.Errorf("the cause is lost: %v", err)
	}
}

func TestAPlanSumsTablesOfOneModelAndUnionsTheirSites(t *testing.T) {
	watched := map[string]proxy.TableSiteRebuild{
		"posts":  {Model: "Post", Sites: proxy.SiteSelector{Names: []string{"web"}}},
		"drafts": {Model: "Post", Sites: proxy.SiteSelector{Names: []string{"blog"}}},
	}
	txns := []changelog.FoldTxn{
		{CommitLSN: "0/10", Tables: map[string]changelog.OpCounts{"posts": {Insert: 1}, "drafts": {Update: 2, Delete: 3}, "other": {Insert: 9}}},
		{CommitLSN: "0/20", Tables: posts(4)},
		{CommitLSN: "0/5", Tables: posts(100)},
	}
	d, err := plan(txns, watched, 0x5)
	if err != nil || d.through != "0/20" {
		t.Fatalf("through %q err %v", d.through, err)
	}
	if got := d.changes["Post"]; got.Insert != 5 || got.Update != 2 || got.Delete != 3 {
		t.Errorf("counts %+v", got)
	}
	if len(d.sites.Names) != 2 {
		t.Errorf("sites %+v", d.sites)
	}
	if _, err := plan([]changelog.FoldTxn{{CommitLSN: "bad"}}, watched, 0); err == nil {
		t.Error("an unreadable LSN must fail the plan")
	}
}

func TestMergeSitesTakesTheDeltaForARowThatCountedNothingYet(t *testing.T) {
	add := proxy.SiteSelector{Names: []string{"web"}}
	if got := mergeSites(&Row{Sites: proxy.SiteSelector{Names: []string{"old"}}}, add); !reflect.DeepEqual(got, add) {
		t.Errorf("a fresh row takes the delta's sites, got %+v", got)
	}
	busy := &Row{Sites: proxy.SiteSelector{Names: []string{"old"}}, Scheduled: 1}
	if got := mergeSites(busy, add); len(got.Names) != 2 {
		t.Errorf("a row with history unions, got %+v", got)
	}
	if got := addCounts(nil, map[string]changelog.OpCounts{"Post": {Insert: 1}}); got["Post"].Insert != 1 {
		t.Errorf("counts into nil: %v", got)
	}
}

func TestANewStoreRunsOnThePoolItWasGiven(t *testing.T) {
	if NewStore(nil) == nil {
		t.Error("NewStore must wrap whatever pool it is given")
	}
}

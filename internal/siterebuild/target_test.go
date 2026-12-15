package siterebuild

import (
	"reflect"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

func TestASupatypeTargetIsReportedAsOnlyItsKindAndHashesDistinctly(t *testing.T) {
	svc := &Service{deps: Deps{Manifest: func() *proxy.RouteManifest {
		return &proxy.RouteManifest{SiteRebuildTarget: &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildSupatype}}
	}}}
	view := viewOfTarget(svc.manifest().SiteRebuildTarget)
	wantView := &targetView{Kind: proxy.SiteRebuildSupatype}
	if !reflect.DeepEqual(view, wantView) {
		t.Errorf("view = %+v, want %+v", view, wantView)
	}
	if svc.targetHash() == hashOf("none") || svc.targetHash() == hashOf("github||||||") {
		t.Errorf("supatype hash = %s, want its own kind hash", svc.targetHash())
	}
}

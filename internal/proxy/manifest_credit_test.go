package proxy

import "testing"

func TestSiteCreditIsReadMergedAndCloned(t *testing.T) {
	base, err := ParseRouteManifestJSON([]byte(`{"site_credit":true}`))
	if err != nil {
		t.Fatal(err)
	}
	clone := CloneRouteManifest(base)
	shared := CloneRouteManifest(base)
	*shared.SiteCredit = false
	if !*base.SiteCredit {
		t.Fatal("the clone shares the flag")
	}
	MergeRouteManifest(base, &RouteManifest{})
	if base.SiteCredit == nil || !*base.SiteCredit {
		t.Fatalf("an overlay that said nothing changed it: %v", base.SiteCredit)
	}
	off := false
	MergeRouteManifest(base, &RouteManifest{SiteCredit: &off})
	if *base.SiteCredit {
		t.Error("an overlay could not turn it off")
	}
	if !*clone.SiteCredit {
		t.Error("the merge wrote through to a clone")
	}
	off = true
	if *base.SiteCredit {
		t.Error("the merged manifest shares the overlay's flag")
	}
}

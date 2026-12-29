package siterebuild

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/data/keyspace"
	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
)

// managedManifest is the manifest a Cloud gateway serves for a tenant config the control plane wrote.
func managedManifest(t *testing.T, raw string) *proxy.RouteManifest {
	t.Helper()
	var tc keyspace.TenantConfig
	if err := json.Unmarshal([]byte(raw), &tc); err != nil {
		t.Fatal(err)
	}
	client := keyspacetest.New().WithTenant("abcd1234", &tc)
	m, err := keyspace.LoadMergedManagedManifest(context.Background(), client, "abcd1234", &proxy.RouteManifest{Schema: "public"})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

const cloudTenantConfig = `{
	"site_rebuild":{
		"page":{"model":"Page","sites":"all"},
		"_global_cv":{"model":"Cv","sites":"all"}},
	"site_rebuild_target":{"kind":"supatype"}}`

// On Cloud the declaration reaches the gateway only through the tenant config, and it is what the
// CLI's `supatype site rebuilds` reads back.
func TestACloudTenantConfigNamesTheTargetAndTheWatchedModels(t *testing.T) {
	a := newAPIRig(t)
	a.manifest = managedManifest(t, cloudTenantConfig)
	code, body := a.call("GET", Base, "")
	var data struct {
		State struct {
			Target   *struct{ Kind string } `json:"target"`
			Watching []string               `json:"watching"`
		} `json:"state"`
	}
	if err := json.Unmarshal(body["data"], &data); code != http.StatusOK || err != nil {
		t.Fatalf("status %d, %v", code, err)
	}
	if data.State.Target == nil || data.State.Target.Kind != proxy.SiteRebuildSupatype {
		t.Errorf("target = %+v, want supatype", data.State.Target)
	}
	if !slices.Equal(data.State.Watching, []string{"Cv", "Page"}) {
		t.Errorf("watching = %v, want Cv and Page", data.State.Watching)
	}
}

// Publishing a page on Cloud asks the control plane for one build that names the change.
func TestPublishingOnCloudAsksTheControlPlaneForABuild(t *testing.T) {
	r := newRig(t)
	r.manifest = managedManifest(t, cloudTenantConfig)
	var paths []string
	var asked struct{ Payload Payload }
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		paths = append(paths, req.URL.Path)
		_ = json.NewDecoder(req.Body).Decode(&asked)
		_, _ = io.WriteString(w, `{"data":{"buildId":"b1","status":"queued"}}`)
	}))
	defer cp.Close()
	r.svc.deps.Sender = &outbound.ControlPlane{BaseURL: cp.URL, TenantID: "abcd1234", Secret: "s",
		Target: func() *proxy.SiteRebuildTarget { return r.manifest.SiteRebuildTarget }}

	r.fold(map[string]changelog.OpCounts{"page": {Update: 1}})
	r.advance(Quiet)
	r.step()

	if !slices.Equal(paths, []string{"/internal/site-rebuilds/abcd1234/builds"}) {
		t.Fatalf("control plane calls = %v, want one build request", paths)
	}
	if asked.Payload.Changes["Page"].Update != 1 || r.rows(StatusSent) != 1 {
		t.Errorf("payload = %+v, sent rows = %d", asked.Payload, r.rows(StatusSent))
	}
}

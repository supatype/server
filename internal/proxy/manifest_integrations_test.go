package proxy

import (
	"encoding/json"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
)

const integrationsManifest = `{
  "schema": "public",
  "integrations": {"acme": {"name": "acme", "events": {
    "signature": {"style": "hmac-base64", "header": "X-Sig", "secret": {"env": ["ACME_SECRET"]}},
    "id": {"header": "X-Id"}, "topic": {"header": "X-Topic"}, "keepHeaders": ["X-Extra"], "maxBytes": 1024}}},
  "sources": {"customers": {"model": "Customer", "integration": "acme", "id": "id",
    "columns": {"id": "external_id"}, "save": ["customers/update"], "remove": ["customers/delete"],
    "map": {"name": "name"}}},
  "erasure": {"customers": {"subject": "external_id", "personal": ["name"]}}
}`

func loadIntegrationsManifest(t *testing.T) *RouteManifest {
	t.Helper()
	m, err := ParseRouteManifestJSON([]byte(integrationsManifest))
	if err != nil {
		t.Fatalf("a manifest with the integration keys failed to load: %v", err)
	}
	return m
}

// The three keys are read from the JSON `supatype push` writes, and a manifest without them loads as
// "none", writing nothing new back out.
func TestTheIntegrationMapsLoadFromTheManifest(t *testing.T) {
	m := loadIntegrationsManifest(t)
	if it := m.Integrations["acme"]; it.Events == nil || it.Events.Signature.Secret.Env[0] != "ACME_SECRET" || it.Events.MaxBytes != 1024 {
		t.Errorf("integrations = %+v", m.Integrations)
	}
	if src := m.Sources["customers"]; src.Integration != "acme" || src.Columns.ID != "external_id" || src.Map["name"] != "name" {
		t.Errorf("sources = %+v", m.Sources)
	}
	if e := m.Erasure["customers"]; e.Subject != "external_id" || len(e.Personal) != 1 {
		t.Errorf("erasure = %+v", m.Erasure)
	}

	old, err := ParseRouteManifestJSON([]byte(`{"schema":"public"}`))
	if err != nil {
		t.Fatal(err)
	}
	if old.Integrations != nil || old.Sources != nil || old.Erasure != nil {
		t.Errorf("a manifest without the keys has %+v %+v %+v", old.Integrations, old.Sources, old.Erasure)
	}
	out, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"integrations", "sources", "erasure"} {
		var generic map[string]json.RawMessage
		if err := json.Unmarshal(out, &generic); err != nil {
			t.Fatal(err)
		}
		if _, ok := generic[key]; ok {
			t.Errorf("an empty manifest wrote %q", key)
		}
	}
}

func TestCloneRouteManifestCopiesTheIntegrationMaps(t *testing.T) {
	m := loadIntegrationsManifest(t)
	cp := CloneRouteManifest(m)
	cp.Integrations["acme"].Events.Signature.Secret.Env[0] = "CHANGED"
	cp.Sources["customers"].Map["name"] = "changed"
	cp.Erasure["customers"].Personal[0] = "changed"
	delete(cp.Integrations, "acme")
	if m.Integrations["acme"].Events.Signature.Secret.Env[0] != "ACME_SECRET" ||
		m.Sources["customers"].Map["name"] != "name" || m.Erasure["customers"].Personal[0] != "name" {
		t.Errorf("a change to the clone reached the original: %+v", m)
	}
	if _, ok := m.Integrations["acme"]; !ok {
		t.Error("deleting from the clone deleted from the original")
	}
}

func TestMergeReplacesTheIntegrationMapsWholesale(t *testing.T) {
	base := loadIntegrationsManifest(t)
	overlay := &RouteManifest{
		Integrations: map[string]spec.Integration{"other": {Name: "other"}},
		Sources:      map[string]spec.Source{},
	}
	MergeRouteManifest(base, overlay)
	if _, kept := base.Integrations["acme"]; kept || base.Integrations["other"].Name != "other" {
		t.Errorf("integrations were merged key by key: %+v", base.Integrations)
	}
	if len(base.Sources) != 0 {
		t.Errorf("an empty overlay map did not clear the sources: %+v", base.Sources)
	}
	if len(base.Erasure) != 1 {
		t.Errorf("an overlay that says nothing about erasure changed it: %+v", base.Erasure)
	}
}

func TestMergeCopiesTheOverlayRatherThanSharingIt(t *testing.T) {
	overlay := loadIntegrationsManifest(t)
	base := &RouteManifest{}
	MergeRouteManifest(base, overlay)
	base.Integrations["acme"].Events.KeepHeaders[0] = "changed"
	if overlay.Integrations["acme"].Events.KeepHeaders[0] != "X-Extra" {
		t.Error("the merged manifest shares memory with the overlay")
	}
}

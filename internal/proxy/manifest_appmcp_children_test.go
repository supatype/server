package proxy

import (
	"encoding/json"
	"slices"
	"testing"
)

const childrenManifestJSON = `{
  "schema": "public",
  "mcp_app": {
    "enabled": true,
    "models": [
      {"model": "Interface", "table": "interface", "operations": ["read", "create", "update"], "key": ["id"], "fields": [],
       "versions": false, "drafts": true,
       "children": [{"field": "fields", "table": "interface_field", "schema": "public",
         "foreign_key": ["interface_id"], "references": ["id"], "ops": ["create", "update", "delete"], "max": 20}]},
      {"model": "Plain", "table": "plain", "operations": ["read"], "key": ["id"], "fields": []}
    ]
  }
}`

func TestTheManifestReadsChildrenAndDrafts(t *testing.T) {
	var m RouteManifest
	if err := json.Unmarshal([]byte(childrenManifestJSON), &m); err != nil {
		t.Fatal(err)
	}
	parent, plain := m.MCPApp.Models[0], m.MCPApp.Models[1]
	if !parent.Drafts || plain.Drafts {
		t.Errorf("drafts = %v and %v, want true and false", parent.Drafts, plain.Drafts)
	}
	if len(plain.Children) != 0 {
		t.Errorf("a model with no children key reads %v, want none", plain.Children)
	}
	c, ok := parent.Child("fields")
	if !ok || c.Table != "interface_field" || c.Schema != "public" || c.Max != 20 ||
		!slices.Equal(c.ForeignKey, []string{"interface_id"}) || !slices.Equal(c.References, []string{"id"}) ||
		!slices.Equal(c.Ops, []string{"create", "update", "delete"}) {
		t.Errorf("child = %+v (found %v)", c, ok)
	}
	if _, ok := parent.Child("nope"); ok {
		t.Error("Child found a relation that is not declared")
	}
}

func TestACloneDoesNotShareChildren(t *testing.T) {
	var m RouteManifest
	if err := json.Unmarshal([]byte(childrenManifestJSON), &m); err != nil {
		t.Fatal(err)
	}
	clone := CloneRouteManifest(&m)
	clone.MCPApp.Models[0].Children[0].Ops[0] = "changed"
	clone.MCPApp.Models[0].Children[0].ForeignKey[0] = "changed"
	clone.MCPApp.Models[0].Children[0].Table = "changed"
	got := m.MCPApp.Models[0].Children[0]
	if got.Ops[0] != "create" || got.ForeignKey[0] != "interface_id" || got.Table != "interface_field" {
		t.Errorf("the clone shares memory with the original: %+v", got)
	}
}

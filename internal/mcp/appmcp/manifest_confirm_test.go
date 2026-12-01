package appmcp

import (
	"encoding/json"
	"testing"
)

// An absent confirm_delete means true, as in the project's manifest, so a model that says nothing keeps
// the confirm argument on its delete tool. Only an explicit false drops it.
func TestModelConfirmDeleteDefaultsToTrue(t *testing.T) {
	for name, tc := range map[string]struct {
		doc  string
		want bool
	}{
		"absent": {`{"model":"Task"}`, true},
		"true":   {`{"model":"Task","confirm_delete":true}`, true},
		"false":  {`{"model":"Task","confirm_delete":false}`, false},
	} {
		var m Model
		if err := json.Unmarshal([]byte(tc.doc), &m); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if m.ConfirmDelete != tc.want {
			t.Errorf("%s: ConfirmDelete = %v, want %v", name, m.ConfirmDelete, tc.want)
		}
	}
	var man Manifest
	if err := json.Unmarshal([]byte(`{"models":[{"model":"A"},{"model":"B","confirm_delete":false}]}`), &man); err != nil {
		t.Fatal(err)
	}
	if !man.Models[0].ConfirmDelete || man.Models[1].ConfirmDelete {
		t.Errorf("manifest models: %+v", man.Models)
	}
	if err := json.Unmarshal([]byte(`{"model":5}`), &Model{}); err == nil {
		t.Error("a malformed model was accepted")
	}
}

package proxy

import (
	"slices"
	"testing"
)

func narrowFixture() *AppMCP {
	return &AppMCP{
		Enabled: true,
		Models: []AppMCPModel{
			{Model: "Task", Table: "task", Operations: []string{"read", "create", "delete"}},
			{Model: "Note", Table: "note", Operations: []string{"read"}},
		},
	}
}

// The overlay is a union: it removes operations and never restores any the push disabled.
func TestNarrowedIsAUnionOfPushedAndStored(t *testing.T) {
	app := narrowFixture()
	app.DisabledOperations = map[string]DisabledOps{"Task": {Operations: []string{"create"}}}

	got := app.Narrowed(map[string]DisabledOps{"Task": {Operations: []string{"delete", "create"}}, "Note": {All: true}})

	if !got.Disabled("Task", "create") || !got.Disabled("Task", "delete") || got.Disabled("Task", "read") {
		t.Errorf("Task disabled = %v, want create and delete only", got.DisabledOperations["Task"])
	}
	if !got.Disabled("Note", "read") {
		t.Error("Note should be off")
	}
	if n := len(got.DisabledOperations["Task"].Operations); n != 2 {
		t.Errorf("Task lists %d operations, want 2 without duplicates", n)
	}
	// "all" from either side wins, and the pushed value is never written into.
	if !app.Narrowed(map[string]DisabledOps{"Task": {All: true}}).Disabled("Task", "read") {
		t.Error("all did not switch the model off")
	}
	if slices.Contains(app.DisabledOperations["Task"].Operations, "delete") || app.DisabledOperations["Note"].All {
		t.Error("Narrowed wrote into the pushed section")
	}
}

// An operation or model the schema does not declare changes nothing a caller can reach, and a model
// the schema later drops falls out of what is served.
func TestNarrowedEntriesForDroppedThingsDoNothing(t *testing.T) {
	got := narrowFixture().Narrowed(map[string]DisabledOps{"Gone": {All: true}, "Task": {Operations: []string{"publish"}}})
	served := got.Served()
	if len(served) != 2 || !slices.Equal(served[0].Operations, []string{"read", "create", "delete"}) {
		t.Errorf("served = %+v, want both models untouched", served)
	}
}

func TestNarrowedWithNothingIsTheSameSection(t *testing.T) {
	app := narrowFixture()
	if app.Narrowed(nil) != app || app.Narrowed(map[string]DisabledOps{}) != app {
		t.Error("an empty overlay should return the section itself")
	}
	var none *AppMCP
	if none.Narrowed(map[string]DisabledOps{"*": {All: true}}) != nil {
		t.Error("a nil section stays nil")
	}
}

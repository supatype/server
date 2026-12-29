package studiobootstrap

import (
	"reflect"
	"testing"
)

// A public row rule does not make a table shareable when a column is answered
// differently depending on who reads it.
func TestIdentityScopedTablesReadsFieldRules(t *testing.T) {
	ast := []byte(`{"models":[
		{"name":"a","annotations":{"platform":{"access":{"read":{"type":"public"},
			"fields":{"salary":{"read":{"type":"role","roles":["admin"]}}}}}}},
		{"name":"b","annotations":{"platform":{"access":{"read":{"type":"public"},
			"fields":{"secret":{"read":{"type":"private"}}}}}}},
		{"name":"c","annotations":{"platform":{"access":{"read":{"type":"public"},
			"fields":{"note":{"read":{"type":"public"}},"title":{"write":{"type":"role","roles":["admin"]}}}}}}},
		{"name":"d","annotations":{"platform":{"access":{"read":{"type":"public"},"fields":"unreadable"}}}},
		{"name":"e","annotations":{"platform":{"access":{"read":{"type":"public"},
			"fields":{"x":{"read":"unreadable"}}}}}}
	]}`)

	got, err := identityScopedTablesFromAST(ast)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"a": true, "b": true, "c": false, "d": true, "e": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

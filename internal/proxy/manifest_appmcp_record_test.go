package proxy

import (
	"encoding/json"
	"testing"
)

func TestAModelIsNamedByItsOwnKeyShapeOnly(t *testing.T) {
	one := AppMCPModel{Model: "Post", Key: []string{"id"}}
	none := AppMCPModel{Model: "Old"}
	two := AppMCPModel{Model: "Seat", Key: []string{"org", "seat"}}
	cases := []struct {
		name  string
		model AppMCPModel
		args  string
		want  bool
	}{
		{"one field by record_id", one, `{"record_id":"p1"}`, true},
		{"a model with no recorded key by record_id", none, `{"record_id":"p1"}`, true},
		{"one field by record_key", one, `{"record_key":{"id":"p1"}}`, false},
		{"one field with both", one, `{"record_id":"p1","record_key":{"id":"p1"}}`, false},
		{"one field with neither", one, `{}`, false},
		{"two fields by record_key", two, `{"record_key":{"org":"acme","seat":3}}`, true},
		{"two fields, strings", two, `{"record_key":{"org":"acme","seat":"3"}}`, true},
		{"two fields by record_id", two, `{"record_id":"acme"}`, false},
		{"two fields with both", two, `{"record_id":"a","record_key":{"org":"acme","seat":3}}`, false},
		{"two fields with neither", two, `{}`, false},
		{"a partial key", two, `{"record_key":{"org":"acme"}}`, false},
		{"an extra part", two, `{"record_key":{"org":"acme","seat":3,"foo":1}}`, false},
		{"a part under another name", two, `{"record_key":{"org":"acme","team":3}}`, false},
		{"a key that is not an object", two, `{"record_key":"acme"}`, false},
		{"a null key", two, `{"record_key":null}`, false},
		{"a list key", two, `{"record_key":["acme",3]}`, false},
		{"a blank part", two, `{"record_key":{"org":"acme","seat":" "}}`, false},
		{"an empty part", two, `{"record_key":{"org":"acme","seat":""}}`, false},
		{"an empty key", two, `{"record_key":{}}`, false},
		{"a boolean part", two, `{"record_key":{"org":"acme","seat":true}}`, false},
		{"a null part", two, `{"record_key":{"org":"acme","seat":null}}`, false},
		{"an object part", two, `{"record_key":{"org":"acme","seat":{"n":3}}}`, false},
	}
	for _, tc := range cases {
		var args map[string]json.RawMessage
		if err := json.Unmarshal([]byte(tc.args), &args); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := tc.model.NamesRecordBy(args); got != tc.want {
			t.Errorf("%s: NamesRecordBy(%s) = %v, want %v", tc.name, tc.args, got, tc.want)
		}
	}
}

package recordkey

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestParseReadsOnlyNonBlankStringsAndNumbers(t *testing.T) {
	good := map[string]string{`"a"`: "a", `1`: "1", `1.5`: "1.5", `1e2`: "1e2", `-3`: "-3"}
	for v, want := range good {
		key, err := Parse(json.RawMessage(`{"org":"o","seat":` + v + `}`))
		if err != nil || key["seat"] != want || key["org"] != "o" {
			t.Errorf("%s: %v, %v", v, key, err)
		}
	}
	for _, v := range []string{`true`, `false`, `null`, `""`, `" "`, `{"n":1}`, `[1]`} {
		var part *PartError
		if _, err := Parse(json.RawMessage(`{"org":"o","seat":` + v + `}`)); !errors.As(err, &part) && err == nil {
			t.Errorf("%s was accepted", v)
		}
	}
	_, err := Parse(json.RawMessage(`{"seat":true,"org":null}`))
	var part *PartError
	if !errors.As(err, &part) || part.Column != "org" || part.Error() == "" {
		t.Errorf("err = %v, want the first bad column in name order", err)
	}
}

func TestParseRefusesWhatIsNotAKeyObject(t *testing.T) {
	for _, v := range []string{`"s"`, `null`, `[1]`, `1`, ``, `{`} {
		if _, err := Parse(json.RawMessage(v)); !errors.Is(err, ErrNotObject) {
			t.Errorf("%q: %v", v, err)
		}
	}
	if _, err := Parse(json.RawMessage(`{}`)); !errors.Is(err, ErrEmpty) {
		t.Errorf("{}: %v", err)
	}
}

func TestChooseWantsExactlyOne(t *testing.T) {
	if !errors.Is(Choose(true, true), ErrBoth) || !errors.Is(Choose(false, false), ErrNeither) || Choose(true, false) != nil || Choose(false, true) != nil {
		t.Error("Choose does not demand exactly one")
	}
}

func TestNamesWantsEveryColumnAndNothingElse(t *testing.T) {
	cols := []string{"org", "seat"}
	for name, tc := range map[string]struct {
		key  map[string]string
		want bool
	}{
		"exact": {map[string]string{"org": "a", "seat": "1"}, true}, "partial": {map[string]string{"org": "a"}, false},
		"extra": {map[string]string{"org": "a", "seat": "1", "x": "2"}, false}, "other": {map[string]string{"org": "a", "team": "1"}, false},
	} {
		if Names(cols, tc.key) != tc.want {
			t.Errorf("%s", name)
		}
	}
	if Names(nil, map[string]string{}) {
		t.Error("a key with no columns named a record")
	}
}

func TestRefWordsAndSnapshotQuery(t *testing.T) {
	one := Ref{ID: "p1"}
	if one.Words([]string{"id"}) != "p1" || one.SnapshotQuery().Encode() != "record_id=eq.p1" {
		t.Errorf("one field: %q %q", one.Words(nil), one.SnapshotQuery().Encode())
	}
	many := Ref{Key: map[string]string{"seat": "3", "org": "acme"}}
	if many.Words([]string{"org", "seat"}) != "org=acme, seat=3" || many.SnapshotQuery().Encode() != "record_org=eq.acme&record_seat=eq.3" {
		t.Errorf("composite: %q %q", many.Words([]string{"org", "seat"}), many.SnapshotQuery().Encode())
	}
	if len((Ref{Key: map[string]string{}}).SnapshotQuery()) != 0 {
		t.Error("an empty key made a filter")
	}
}

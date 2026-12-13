package siterebuild

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/proxy"
)

// The contract's example body, key for key.
func TestPayloadMatchesTheContractExample(t *testing.T) {
	row := &Row{
		ID: "0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77", Reason: ReasonChanges, Sites: proxy.AllSites(),
		Changes:       map[string]changelog.OpCounts{"Post": {Insert: 3, Update: 1}},
		FirstChangeAt: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC), LastChangeAt: time.Date(2026, 12, 13, 10, 0, 41, 0, time.UTC),
	}
	raw, err := PayloadFor(row, "abcd1234", "production")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"rebuildId":"0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77","project":"abcd1234","environment":"production","reason":"changes","sites":"all","changes":{"Post":{"insert":3,"update":1,"delete":0}},"scheduled":0,"firstChangeAt":"2026-12-13T10:00:00Z","lastChangeAt":"2026-12-13T10:00:41Z"}`
	if string(raw) != want {
		t.Errorf("body = %s\nwant   %s", raw, want)
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(raw, &keys)
	if len(keys) != 9 {
		t.Errorf("%d top-level keys, GitHub allows ten and the contract has nine", len(keys))
	}
}

func TestATestPayloadHasNoChangesAndSaysTest(t *testing.T) {
	raw, err := TestPayloadFor("id-1", "p", "e", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	var got Payload
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Reason != "test" || got.RebuildID != "id-1" || !reflect.DeepEqual(got.Changes, map[string]changelog.OpCounts{}) {
		t.Errorf("payload = %+v", got)
	}
}

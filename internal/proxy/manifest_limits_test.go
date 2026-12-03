package proxy

import (
	"encoding/json"
	"testing"
)

// The plan's function deadlines ride the manifest as a `limits` object. Before it existed the
// decoder dropped the key, so a tier value written by the control plane never reached the proxy.
func TestManifestCarriesFunctionLimitsThroughAJSONRoundTrip(t *testing.T) {
	m, err := ParseRouteManifestJSON([]byte(`{"limits":{"functions_timeout_ms":400000,"functions_first_byte_ms":150000}}`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Limits map[string]int64 `json:"limits"`
	}
	if err := json.Unmarshal(out, &envelope); err != nil {
		t.Fatal(err)
	}
	generic := map[string]map[string]int64{"limits": envelope.Limits}
	got := generic["limits"]
	if got["functions_timeout_ms"] != 400000 || got["functions_first_byte_ms"] != 150000 {
		t.Fatalf("limits after a round trip = %v (manifest JSON %s)", got, out)
	}
}

func TestManifestWithoutLimitsWritesNoLimitsKey(t *testing.T) {
	out, err := json.Marshal(&RouteManifest{Schema: "public"})
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(out, &generic); err != nil {
		t.Fatal(err)
	}
	if _, ok := generic["limits"]; ok {
		t.Fatalf("an unlimited manifest wrote a limits key: %s", out)
	}
}

func TestMergeAndCloneKeepFunctionLimits(t *testing.T) {
	overlay, err := ParseRouteManifestJSON([]byte(`{"limits":{"functions_timeout_ms":150000}}`))
	if err != nil {
		t.Fatal(err)
	}
	base := &RouteManifest{Schema: "public"}
	MergeRouteManifest(base, overlay)
	cloned := CloneRouteManifest(base)
	out, _ := json.Marshal(cloned)
	var envelope struct {
		Limits map[string]int64 `json:"limits"`
	}
	if err := json.Unmarshal(out, &envelope); err != nil {
		t.Fatal(err)
	}
	generic := map[string]map[string]int64{"limits": envelope.Limits}
	if generic["limits"]["functions_timeout_ms"] != 150000 {
		t.Fatalf("limits lost across merge and clone: %s", out)
	}
}

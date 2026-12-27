package proxy

import (
	"encoding/json"
	"testing"
)

func functionCORSOf(t *testing.T, doc string) FunctionCORSMap {
	t.Helper()
	m, err := ParseRouteManifestJSON([]byte(doc))
	if err != nil {
		t.Fatalf("%s: %v", doc, err)
	}
	return m.FunctionCORS
}

func TestAManifestWithAMalformedFunctionCORSStillLoads(t *testing.T) {
	for _, doc := range []string{`{"function_cors":"self"}`, `{"function_cors":[1]}`, `{"function_cors":7}`} {
		if got := functionCORSOf(t, doc); got == nil || len(got) != 0 {
			t.Errorf("%s: read as %v, want an empty map", doc, got)
		}
	}
	for _, doc := range []string{`{}`, `{"function_cors":null}`} {
		if got := functionCORSOf(t, doc); got != nil {
			t.Errorf("%s: read as %v, want nil", doc, got)
		}
	}
}

func TestAnOverlayReplacesFunctionCORSWholesale(t *testing.T) {
	base := &RouteManifest{FunctionCORS: FunctionCORSMap{"a": json.RawMessage(`"self"`)}}
	MergeRouteManifest(base, &RouteManifest{})
	if len(base.FunctionCORS) != 1 {
		t.Fatalf("an overlay that says nothing changed it: %v", base.FunctionCORS)
	}
	MergeRouteManifest(base, &RouteManifest{FunctionCORS: FunctionCORSMap{"b": json.RawMessage(`"self"`)}})
	if _, stale := base.FunctionCORS["a"]; stale || len(base.FunctionCORS) != 1 {
		t.Errorf("merged per key: %v", base.FunctionCORS)
	}
	clone := CloneRouteManifest(base)
	delete(clone.FunctionCORS, "b")
	if len(base.FunctionCORS) != 1 {
		t.Errorf("the clone shares the map: %v", base.FunctionCORS)
	}
}

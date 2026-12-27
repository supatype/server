package proxy

import (
	"context"
	"encoding/json"
	"maps"
)

// FunctionCORSMap is the manifest's `function_cors`: function name to that function's own CORS,
// written by `supatype push` from `functions.settings.<name>.cors`. A value is the string "self" or
// {"origins": [...]}. Values are kept as sent and read per request, so one bad entry never
// refuses the whole manifest.
type FunctionCORSMap map[string]json.RawMessage

// UnmarshalJSON reads a value that is not an object as an empty map rather than an error: the manifest
// still loads, and every function follows the project's list. Empty, not nil, so a layer that carries
// it also clears what a lower layer said.
func (m *FunctionCORSMap) UnmarshalJSON(data []byte) error {
	raw := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &raw); err != nil {
		raw = map[string]json.RawMessage{}
	}
	*m = raw
	return nil
}

// mergeFunctionCORS takes the overlay's map wholesale: a setting removed from the project has to stop
// at once. An overlay that says nothing (nil) leaves the base alone; an empty one clears it.
func mergeFunctionCORS(base, overlay *RouteManifest) {
	if overlay.FunctionCORS != nil {
		base.FunctionCORS = maps.Clone(overlay.FunctionCORS)
	}
}

type upstreamCORSKey struct{}

// WithUpstreamCORS marks a request whose upstream decides CORS itself: New leaves the answer's
// Access-Control-* headers as the upstream sent them.
func WithUpstreamCORS(ctx context.Context) context.Context {
	return context.WithValue(ctx, upstreamCORSKey{}, true)
}

func upstreamDecidesCORS(ctx context.Context) bool {
	decides, _ := ctx.Value(upstreamCORSKey{}).(bool)
	return decides
}

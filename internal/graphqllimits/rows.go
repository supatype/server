package graphqllimits

import (
	"bytes"
	"encoding/json"
)

// CapRows limits every connection in a GraphQL response body to max edges. A connection is
// any object with an "edges" array, wherever it sits, so nested connections are capped too.
// Where edges are dropped, pageInfo says another page exists and endCursor points at the last
// edge kept, so a client that pages on follows on from where the cap stopped.
//
// A body that is not JSON, or has nothing to cap, is returned as it came.
func CapRows(body []byte, max int) []byte {
	if max <= 0 || !bytes.Contains(body, []byte(`"edges"`)) {
		return body
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return body
	}
	if !capNode(doc, max) {
		return body
	}
	// A value decoded from JSON always encodes again.
	out, _ := json.Marshal(doc)
	return out
}

// capNode reports whether it dropped any edge.
func capNode(node any, max int) bool {
	changed := false
	switch n := node.(type) {
	case map[string]any:
		if edges, ok := n["edges"].([]any); ok && len(edges) > max {
			n["edges"] = edges[:max]
			markTruncated(n, edges[max-1])
			changed = true
		}
		for _, child := range n {
			if capNode(child, max) {
				changed = true
			}
		}
	case []any:
		for _, child := range n {
			if capNode(child, max) {
				changed = true
			}
		}
	}
	return changed
}

func markTruncated(conn map[string]any, lastKept any) {
	info, ok := conn["pageInfo"].(map[string]any)
	if !ok {
		return
	}
	info["hasNextPage"] = true
	if edge, ok := lastKept.(map[string]any); ok {
		if cursor, ok := edge["cursor"]; ok {
			info["endCursor"] = cursor
		}
	}
}

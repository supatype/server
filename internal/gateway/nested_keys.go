package gateway

import (
	"encoding/json"
	"slices"
)

// Go matches a struct's JSON fields without regard to case, so a body decoded into nestedBody would honour
// "RECORD" or "Children" while the Studio write guard, which reads the same body as a map with exact keys,
// would see nothing to guard. The route therefore accepts only the exact lowercase names, at the top level
// and inside each relation's lists, so the guard and the route always read the same body.

var (
	nestedBodyKeys  = []string{"op", "key", "record", "children", "version_bump", "change_summary", "expected_version"}
	nestedListsKeys = []string{opCreate, opUpdate, opDelete}
)

// exactKeys reports whether every key of the JSON object raw is one of names, spelled exactly. A value
// that is not an object has no keys to refuse: the decoder that follows refuses it.
func exactKeys(raw json.RawMessage, names []string) bool {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return true
	}
	for k := range obj {
		if !slices.Contains(names, k) {
			return false
		}
	}
	return true
}

// exactNestedKeys holds a nested body to the exact key names, relation by relation.
func exactNestedKeys(raw []byte) bool {
	if !exactKeys(raw, nestedBodyKeys) {
		return false
	}
	var top struct {
		Children map[string]json.RawMessage `json:"children"`
	}
	if json.Unmarshal(raw, &top) != nil {
		return true
	}
	for _, lists := range top.Children {
		if !exactKeys(lists, nestedListsKeys) {
			return false
		}
	}
	return true
}

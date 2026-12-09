package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

const goldenPath = "testdata/project_tools_list.golden.json"

// projectToolsListJSON is the project MCP's tools/list answer for an admin, one tool per entry in
// name order, as the wire carries it.
func projectToolsListJSON(t *testing.T) []byte {
	t.Helper()
	rig := newRig(t, "admin", &fakeUpstream{}, nil)
	res, err := rig.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(res.Tools, func(i, j int) bool { return res.Tools[i].Name < res.Tools[j].Name })
	raw, err := json.MarshalIndent(res.Tools, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(raw, '\n')
}

// The project MCP's tools/list is what connected clients have cached and reviewed, so it must not
// change by accident. Set UPDATE_GOLDEN=1 to rewrite the file when a change is meant.
func TestProjectToolsListMatchesGolden(t *testing.T) {
	got := projectToolsListJSON(t)
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.MkdirAll(filepath.Dir(goldenPath), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenPath, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("tools/list differs from %s; rerun with UPDATE_GOLDEN=1 if the change is meant", goldenPath)
	}
}

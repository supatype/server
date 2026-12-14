package serverdb

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

func TestLoadOrdersByNumberAndIgnoresOtherFiles(t *testing.T) {
	set := MigrationSet{Schema: "integrations", Files: fstest.MapFS{
		"0003_connections.sql": {Data: []byte("select 3")},
		"0002_events.sql":      {Data: []byte("select 2")},
		".gitkeep":             {Data: nil},
		"README.md":            {Data: []byte("not a migration")},
		"2_short.sql":          {Data: []byte("not four digits")},
	}}
	got, err := set.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Version != 2 || got[0].Name != "events" || got[1].Version != 3 || got[1].SQL != "select 3" {
		t.Errorf("loaded = %+v", got)
	}
}

func TestLoadRefusesTwoFilesWithOneNumber(t *testing.T) {
	set := MigrationSet{Schema: "integrations", Files: fstest.MapFS{
		"0002_a.sql": {Data: []byte("select 1")},
		"0002_b.sql": {Data: []byte("select 2")},
	}}
	_, err := set.Load()
	if err == nil || !strings.Contains(err.Error(), "share version 2") {
		t.Errorf("want a shared-version error, got %v", err)
	}
}

func TestAnEmptySetLoadsNothing(t *testing.T) {
	got, err := MigrationSet{Schema: "integrations", Files: fstest.MapFS{".gitkeep": {}}}.Load()
	if err != nil || len(got) != 0 {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestTheMissingSchemaMessageNamesTheSchemaAndWhoCreatesIt(t *testing.T) {
	msg := MissingSchemaMessage("integrations")
	for _, want := range []string{`schema "integrations" does not exist`, "Postgres image or the provisioner must create it"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	err := fmt.Errorf("%w: %s", ErrSchemaMissing, msg)
	if !IsSchemaMissing(err) || IsSchemaMissing(errors.New("other")) || IsSchemaMissing(nil) {
		t.Error("IsSchemaMissing does not tell the missing-schema failure apart")
	}
}

package studiobootstrap

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/supatype/server/internal/data"
)

// writeProtectionTTL bounds how stale the classification may be, for the same reason as
// draftTablesTTL: it is consulted on a request path and changes only on a push.
const writeProtectionTTL = 30 * time.Second

var writeProtection = classification[map[string]TableProtection]{ttl: writeProtectionTTL}

// TableProtection is what a request acting as Studio may not write on one table, because the
// database or the caller's identity owns it.
type TableProtection struct {
	// Owners are the columns that record who a row belongs to (see ownerColumns).
	Owners []string
	// Key is the primary key column of a model keyed on one field. It is empty when the model
	// declares none and when it is keyed on several: read Keys, which holds them all.
	Key string
	// Keys are every primary key column in sorted order (the snapshot lists a model's fields as an
	// unordered object, so declared order is not recoverable). Empty when the model declares none.
	Keys []string
	// KeyGenerated says the database fills the key, so a create never needs one from the caller. For a
	// model keyed on several fields it says the database fills every one of them.
	KeyGenerated bool
	// Managed are the other columns the database fills: generated columns and timestamps that
	// default to now. The key is not listed here.
	Managed []string
}

// KeyColumns are the table's key columns: Keys, or Key alone for a protection built with only that.
func (p TableProtection) KeyColumns() []string {
	if len(p.Keys) == 0 && p.Key != "" {
		return []string{p.Key}
	}
	return p.Keys
}

// WriteProtection returns each table's protected columns, keyed by table name, read from the
// snapshot the last push wrote. The second result is false when it could not be read.
//
// A snapshot pushed by an engine that predates `annotations.db.authUserId` names no owner
// columns, so only the key and the server-managed columns are protected for that project.
func WriteProtection(ctx context.Context, resources *data.Resources) (map[string]TableProtection, bool) {
	return writeProtection.get(ctx, resources, writeProtectionFromAST)
}

// studioWriteGuardMarker is the key, at the snapshot's root, that an engine which enforces the
// protected columns in the database writes, with studioWriteGuardDatabase as its value. That
// engine puts a trigger on every model table that keeps owners, database-made keys and
// timestamps for a request carrying the Studio write claim, whatever path the write takes.
const (
	studioWriteGuardMarker   = "studioWriteGuard"
	studioWriteGuardDatabase = "database"
)

var databaseGuard = classification[bool]{ttl: writeProtectionTTL}

// DatabaseGuardsStudioWrites reports whether the last push was made by an engine that enforces
// the protected columns in the database, read from the snapshot's marker. The second result is
// false when the snapshot could not be read.
//
// TODO(post-launch): once every supported engine writes the marker (one release after it
// shipped), delete the proxy fallback this decides on: write_guard_update.go,
// write_guard_drafts.go, the RPC list in write_guard.go and this marker read. See
// plans/Post-Launch-Followups.md, item 32.
func DatabaseGuardsStudioWrites(ctx context.Context, resources *data.Resources) (bool, bool) {
	return databaseGuard.get(ctx, resources, databaseGuardFromAST)
}

// databaseGuardFromAST is the pure half: snapshot bytes in, whether the marker is set out.
func databaseGuardFromAST(raw []byte) (bool, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return false, err
	}
	var marker string
	if json.Unmarshal(root[studioWriteGuardMarker], &marker) != nil {
		return false, nil
	}
	return marker == studioWriteGuardDatabase, nil
}

// protectionAst is the part of the snapshot this classification reads.
type protectionAst struct {
	Models []struct {
		Name    string                     `json:"name"`
		Fields  map[string]protectionField `json:"fields"`
		Options struct {
			Timestamps bool `json:"timestamps"`
		} `json:"options"`
		Annotations struct {
			DB struct {
				TableName string `json:"tableName"`
			} `json:"db"`
			Platform struct {
				Access map[string]json.RawMessage `json:"access"`
			} `json:"platform"`
		} `json:"annotations"`
	} `json:"models"`
}

type protectionField struct {
	Kind        string          `json:"kind"`
	PrimaryKey  bool            `json:"primaryKey"`
	Default     json.RawMessage `json:"default"`
	Annotations struct {
		DB struct {
			AuthUserID      bool `json:"authUserId"`
			ServerGenerated bool `json:"serverGenerated"`
		} `json:"db"`
	} `json:"annotations"`
}

// writeProtectionFromAST is the pure half: snapshot bytes in, the protections out.
func writeProtectionFromAST(raw []byte) (map[string]TableProtection, error) {
	var shape protectionAst
	if err := json.Unmarshal(raw, &shape); err != nil {
		return nil, err
	}
	out := make(map[string]TableProtection, len(shape.Models))
	for _, m := range shape.Models {
		table := m.Annotations.DB.TableName
		if table == "" {
			table = m.Name
		}
		p := protectionOf(m.Fields, m.Annotations.Platform.Access["create"])
		if m.Options.Timestamps {
			p.Managed = appendMissingTimestamps(p.Managed, m.Fields)
		}
		out[table] = p
	}
	return out, nil
}

// protectionOf classifies one model's fields.
func protectionOf(fields map[string]protectionField, createRule json.RawMessage) TableProtection {
	var p TableProtection
	p.Owners = ownerColumns(createRule, fields)
	generated := true
	for name, f := range fields {
		switch {
		case f.PrimaryKey:
			p.Keys = append(p.Keys, name)
			generated = generated && databaseFills(f)
		case databaseFills(f) && (f.Annotations.DB.ServerGenerated || isNowTimestamp(f)):
			p.Managed = append(p.Managed, name)
		}
	}
	slices.Sort(p.Managed)
	// Map order is random, so the key is sorted before anything reads it.
	slices.Sort(p.Keys)
	p.KeyGenerated = len(p.Keys) > 0 && generated
	if len(p.Keys) == 1 {
		p.Key = p.Keys[0]
	}
	return p
}

// ownerColumns is what counts as an owner column: an auth user id field that the model's create
// rule names with an owner rule (also inside any or all). It is the CLI's `callerOwnedIds`, which
// mirrors the engine's `default_owner_to_caller`, so a plain `SupatypeAuthUserId` field no rule
// names (an "assignee") stays editable. Change this one function to widen or narrow the set.
func ownerColumns(createRule json.RawMessage, fields map[string]protectionField) []string {
	var named []string
	collectOwners(createRule, &named)
	var owners []string
	for _, name := range named {
		if f, ok := fields[name]; ok && f.Annotations.DB.AuthUserID && !slices.Contains(owners, name) {
			owners = append(owners, name)
		}
	}
	slices.Sort(owners)
	return owners
}

// collectOwners appends every field an owner rule names, looking inside any and all.
func collectOwners(raw json.RawMessage, into *[]string) {
	if len(raw) == 0 {
		return
	}
	var r struct {
		Type  string            `json:"type"`
		Field string            `json:"field"`
		Rules []json.RawMessage `json:"rules"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return
	}
	switch r.Type {
	case "owner":
		if r.Field != "" {
			*into = append(*into, r.Field)
		}
	case "any", "all":
		for _, sub := range r.Rules {
			collectOwners(sub, into)
		}
	}
}

// databaseFills says the database supplies this column's value when a create leaves it out:
// it has a default, is generated, or is a serial.
func databaseFills(f protectionField) bool {
	if f.Annotations.DB.ServerGenerated || f.Kind == "serial" || f.Kind == "bigSerial" {
		return true
	}
	return len(f.Default) > 0 && string(f.Default) != "null"
}

// isNowTimestamp is a date or timestamp column that defaults to now (created_at, updated_at).
func isNowTimestamp(f protectionField) bool {
	switch f.Kind {
	case "datetime", "date", "timestamp":
	default:
		return false
	}
	var d struct {
		Kind string `json:"kind"`
	}
	return json.Unmarshal(f.Default, &d) == nil && d.Kind == "now"
}

// appendMissingTimestamps adds the audit pair the `timestamps` option expands to, when the model
// does not declare the columns itself (the option adds them after the declared fields).
func appendMissingTimestamps(managed []string, fields map[string]protectionField) []string {
	for _, name := range []string{"created_at", "updated_at"} {
		if _, declared := fields[name]; !declared && !slices.Contains(managed, name) {
			managed = append(managed, name)
		}
	}
	slices.Sort(managed)
	return managed
}

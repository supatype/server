package mcpserver

import (
	"errors"

	"github.com/supatype/server/internal/studioauth"
)

// Operation is whether a tool call reads or changes data.
type Operation int

// The two kinds of call an acting mode is decided for.
const (
	OpRead Operation = iota
	OpWrite
)

// What resolving a caller or an acting mode can refuse with.
var (
	ErrNotMember     = errors.New("the token's user has no Studio role in this project")
	ErrNoCapability  = errors.New("the user's Studio role does not allow this")
	ErrCannotElevate = errors.New("this Studio role may not act elevated: it needs elevatedSql")
)

// Caller is an Identity the project's gateway has verified, with the Studio
// role and capability set the gateway answered with. Nothing here is derived by
// this service: a token alone grants nothing.
type Caller struct {
	Identity
	Role  string
	Perms studioauth.StudioPermissions
	// Email and Scopes are what the app MCP's gateway verify answered with. Empty on the Studio MCP.
	Email  string
	Scopes []string
}

// ResolveActingMode decides whose authority one tool call runs with, by the same
// rules Studio uses (studioauth.DefaultMode, owner decision 2026-11-27).
//
// A read with no preference acts in the role's Studio default: elevated for a
// role that holds elevatedSql (admin, developer), Studio mode for any other
// reader. A write with no preference acts in Studio mode, so the app's row rules
// are skipped while its field rules, masks and hooks still apply. elevated: true
// asks for the service role and needs elevatedSql. elevated: false asks for
// Studio mode. Every call is audited with the mode it ran in.
//
// A role without the capability for the operation is refused, and so is an
// elevation request from a role that may not elevate, rather than quietly
// downgraded: an empty result that is really a refusal misleads an agent.
func ResolveActingMode(perms studioauth.StudioPermissions, op Operation, elevated *bool) (string, error) {
	if !allows(perms, op) {
		return "", ErrNoCapability
	}
	switch {
	case elevated != nil && *elevated:
		if !perms.ElevatedSQL {
			return "", ErrCannotElevate
		}
		return studioauth.ModeElevated, nil
	case elevated != nil, op == OpWrite:
		return studioauth.ModeStudio, nil
	default:
		return studioauth.DefaultMode(perms), nil
	}
}

func allows(perms studioauth.StudioPermissions, op Operation) bool {
	if op == OpWrite {
		return perms.Write
	}
	return perms.Read
}

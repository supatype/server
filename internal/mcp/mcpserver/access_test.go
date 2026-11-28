package mcpserver

import (
	"errors"
	"testing"

	"github.com/supatype/server/internal/studioauth"
)

func ptr(b bool) *bool { return &b }

func perms(t *testing.T, role string) studioauth.StudioPermissions {
	t.Helper()
	p, ok := studioauth.PermissionsForRole(role)
	if !ok {
		t.Fatalf("role %q unknown to studioauth", role)
	}
	return p
}

func TestResolveActingModeTable(t *testing.T) {
	cases := []struct {
		name     string
		role     string
		op       Operation
		elevated *bool
		want     string
		wantErr  error
	}{
		// Reads follow Studio's default for the role: elevated for a role that
		// holds elevatedSql, Studio mode for any other reader.
		{"admin read default is elevated", "admin", OpRead, nil, studioauth.ModeElevated, nil},
		{"admin read elevated true", "admin", OpRead, ptr(true), studioauth.ModeElevated, nil},
		{"admin read elevated false is studio", "admin", OpRead, ptr(false), studioauth.ModeStudio, nil},
		{"developer read default is elevated", "developer", OpRead, nil, studioauth.ModeElevated, nil},
		{"editor read default is studio", "editor", OpRead, nil, studioauth.ModeStudio, nil},
		{"viewer read default is studio", "viewer", OpRead, nil, studioauth.ModeStudio, nil},
		// Writes act in Studio mode unless the call says elevated: true.
		{"admin write default is studio", "admin", OpWrite, nil, studioauth.ModeStudio, nil},
		{"admin write elevated false is studio", "admin", OpWrite, ptr(false), studioauth.ModeStudio, nil},
		{"admin write elevated true is elevated", "admin", OpWrite, ptr(true), studioauth.ModeElevated, nil},
		{"developer write default is studio", "developer", OpWrite, nil, studioauth.ModeStudio, nil},
		{"developer write elevated true is elevated", "developer", OpWrite, ptr(true), studioauth.ModeElevated, nil},
		{"editor write default is studio", "editor", OpWrite, nil, studioauth.ModeStudio, nil},
		{"editor write elevated true refused", "editor", OpWrite, ptr(true), "", ErrCannotElevate},
		{"editor read elevated true refused", "editor", OpRead, ptr(true), "", ErrCannotElevate},
		{"viewer write refused", "viewer", OpWrite, nil, "", ErrNoCapability},
		{"viewer elevated refused", "viewer", OpRead, ptr(true), "", ErrCannotElevate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveActingMode(perms(t, tc.role), tc.op, tc.elevated)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("mode = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveActingModeWithoutElevatedSQLCannotElevate(t *testing.T) {
	p := perms(t, "admin")
	p.ElevatedSQL = false
	if got, err := ResolveActingMode(p, OpRead, nil); err != nil || got != studioauth.ModeStudio {
		t.Fatalf("got %q, %v; want studio, nil", got, err)
	}
	if _, err := ResolveActingMode(p, OpRead, ptr(true)); !errors.Is(err, ErrCannotElevate) {
		t.Fatalf("error = %v, want ErrCannotElevate", err)
	}
}

func TestResolveActingModeNoCapabilityAtAll(t *testing.T) {
	if _, err := ResolveActingMode(studioauth.StudioPermissions{}, OpRead, nil); !errors.Is(err, ErrNoCapability) {
		t.Fatalf("error = %v, want ErrNoCapability", err)
	}
}

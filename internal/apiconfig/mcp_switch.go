package apiconfig

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"

	"github.com/supatype/server/internal/proxy"
)

// MCPSwitch is the app MCP's runtime switch: the operations an operator has turned off per model, or
// all of them under "*" (Phase-15.6 contract section 8.5). It is laid over the pushed
// `mcp_app.disabled_operations` and can only narrow it, so a push never resets it and it never grants
// what the schema did not.
type MCPSwitch map[string]proxy.DisabledOps

// MCPSwitchStore reads and writes one tenant's switch. Unlike Store it takes the tenant, because one
// server answers many of them under Cloud header tenancy and the switch of one must never reach
// another.
type MCPSwitchStore interface {
	MCPSwitchReader
	Set(ctx context.Context, tenant string, sw MCPSwitch) error
}

// MCPSwitchReader is the half of the store that serving a call needs.
type MCPSwitchReader interface {
	Get(ctx context.Context, tenant string) (MCPSwitch, error)
}

// ─── FileMCPSwitchStore ───────────────────────────────────────────────────────

// FileMCPSwitchStore keeps every tenant's switch in one JSON file, keyed by tenant. An absent file is
// an empty switch for everyone. For dev and self-host, where the working directory persists.
type FileMCPSwitchStore struct {
	path string
	mu   sync.Mutex
}

func NewFileMCPSwitchStore(path string) *FileMCPSwitchStore { return &FileMCPSwitchStore{path: path} }

func (s *FileMCPSwitchStore) read() (map[string]MCPSwitch, error) {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]MCPSwitch{}, nil
	}
	if err != nil {
		return nil, err
	}
	all := map[string]MCPSwitch{}
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, err
	}
	return all, nil
}

func (s *FileMCPSwitchStore) Get(_ context.Context, tenant string) (MCPSwitch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.read()
	if err != nil {
		return nil, err
	}
	return all[tenant], nil
}

func (s *FileMCPSwitchStore) Set(_ context.Context, tenant string, sw MCPSwitch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.read()
	if err != nil {
		return err
	}
	if len(sw) == 0 {
		delete(all, tenant)
	} else {
		all[tenant] = sw
	}
	// A map of strings and string lists always marshals, so there is no error to handle.
	raw, _ := json.MarshalIndent(all, "", "  ")
	return os.WriteFile(s.path, raw, 0o600)
}

// ─── KeyspaceMCPSwitchStore ───────────────────────────────────────────────────

// KeyspaceMCPSwitchStore keeps a tenant's switch in the platform keyspace, beside its api_config, for
// the reasons KeyspaceStore gives: a managed pod's filesystem forgets on restart, and the keyspace is
// durable and shared by every replica.
type KeyspaceMCPSwitchStore struct {
	kv  KV
	key func(tenant string) string
}

// NewKeyspaceMCPSwitchStore names each tenant's key with key, in the keyspace client's own layout.
func NewKeyspaceMCPSwitchStore(kv KV, key func(tenant string) string) *KeyspaceMCPSwitchStore {
	return &KeyspaceMCPSwitchStore{kv: kv, key: key}
}

func (s *KeyspaceMCPSwitchStore) Get(ctx context.Context, tenant string) (MCPSwitch, error) {
	if s == nil || s.kv == nil || !s.kv.Available() {
		return nil, ErrUnavailable
	}
	raw, err := s.kv.GetBytes(ctx, s.key(tenant))
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var sw MCPSwitch
	if err := json.Unmarshal(raw, &sw); err != nil {
		return nil, err
	}
	return sw, nil
}

func (s *KeyspaceMCPSwitchStore) Set(ctx context.Context, tenant string, sw MCPSwitch) error {
	if s == nil || s.kv == nil || !s.kv.Available() {
		return ErrUnavailable
	}
	// A map of strings and string lists always marshals, so there is no error to handle.
	raw, _ := json.Marshal(sw)
	// No TTL: an expiring switch would turn operations back on by itself.
	return s.kv.SetBytes(ctx, s.key(tenant), raw, 0)
}

// Overlay is app with the tenant's switch laid over it, which can only remove exposure. A nil store
// lays nothing over. A switch that cannot be read turns every operation off and says why in err:
// serving what an operator narrowed is the failure the switch exists to prevent. LastKnownMCPSwitch
// is what keeps a store that blinked from getting here.
func Overlay(ctx context.Context, store MCPSwitchReader, tenant string, app *proxy.AppMCP) (*proxy.AppMCP, error) {
	if store == nil || app == nil {
		return app, nil
	}
	sw, err := store.Get(ctx, tenant)
	if err != nil {
		return app.Narrowed(map[string]proxy.DisabledOps{"*": {All: true}}), err
	}
	return app.Narrowed(sw), nil
}

// SelectMCPSwitchStore picks where the switch is kept. A managed deployment always uses the keyspace
// store, whether or not the keyspace was reachable when the process started: the store checks
// availability on every call and fails closed (Overlay then turns every operation off), so a keyspace
// that is down or comes up late never leaves the switch silently unapplied. A file there would be per
// replica and lost on restart, which reads as an empty switch and turns everything back on. Only dev
// and self-host use the file. kv may be nil.
func SelectMCPSwitchStore(managed bool, kv KV, key func(tenant string) string, filePath string) MCPSwitchStore {
	if managed {
		return NewKeyspaceMCPSwitchStore(kv, key)
	}
	return NewFileMCPSwitchStore(filePath)
}

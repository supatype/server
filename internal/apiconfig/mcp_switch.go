package apiconfig

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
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
	Get(ctx context.Context, tenant string) (MCPSwitch, error)
	Set(ctx context.Context, tenant string, sw MCPSwitch) error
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
	raw, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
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
	raw, err := json.Marshal(sw)
	if err != nil {
		return err
	}
	// No TTL: an expiring switch would turn operations back on by itself.
	return s.kv.SetBytes(ctx, s.key(tenant), raw, 0)
}

// Overlay is app with the tenant's switch laid over it, which can only remove exposure. A nil store
// lays nothing over. A switch that cannot be read turns every operation off and says why in err:
// serving what an operator narrowed because the store blinked is the failure the switch exists to
// prevent, and a refused call can be retried.
func Overlay(ctx context.Context, store MCPSwitchStore, tenant string, app *proxy.AppMCP) (*proxy.AppMCP, error) {
	if store == nil || app == nil {
		return app, nil
	}
	sw, err := store.Get(ctx, tenant)
	if err != nil {
		return app.Narrowed(map[string]proxy.DisabledOps{"*": {All: true}}), err
	}
	return app.Narrowed(sw), nil
}

// SwitchTenant is whose switch a request is under. A gateway that serves one project (managedRef set)
// always answers for that project: the X-Supatype-Tenant header is signed by Kong only on a managed
// deployment, and on any other mode a caller could set it to name a tenant with an empty switch and
// walk round their own. Only a server that serves many projects (managedRef empty) reads the header,
// where the tenant signature middleware has already proven it.
func SwitchTenant(r *http.Request, managedRef string) string {
	if ref := strings.TrimSpace(managedRef); ref != "" {
		return ref
	}
	if t := strings.TrimSpace(r.Header.Get("X-Supatype-Tenant")); t != "" {
		return t
	}
	return "local"
}

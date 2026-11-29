package studioauth

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// openWorkingDirectory is a seam. os.OpenRoot(".") fails only when the directory
// the process is running in has been removed underneath it, which is arrangeable
// on Linux and not on Windows.
var openWorkingDirectory = func() (*os.Root, error) { return os.OpenRoot(".") }

// DefaultAdminRoles are allowed Studio admin roles when config/env omit overrides.
var DefaultAdminRoles = []string{"admin", "supatype_admin"}

// AdminRolesFromOverride parses a comma-separated role override, or returns the
// defaults when it is empty. The value comes from configuration; this used to
// read STUDIO_ADMIN_ROLES itself.
func AdminRolesFromOverride(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return append([]string(nil), DefaultAdminRoles...)
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return append([]string(nil), DefaultAdminRoles...)
	}
	return out
}

type adminConfigRoles struct {
	AdminRoles []string `json:"adminRoles"`
}

// ReadAdminConfigFile reads admin-config.json from a relative path under the working directory.
func ReadAdminConfigFile(path string) ([]byte, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, os.ErrNotExist
	}
	clean := filepath.Clean(path)
	if filepath.IsAbs(clean) {
		return nil, fmt.Errorf("admin config path must be relative")
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return nil, fmt.Errorf("admin config path escapes working directory")
	}
	root, err := openWorkingDirectory()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(clean)
}

// AdminRolesFromConfigFile merges adminRoles from admin-config.json when present,
// over any comma-separated override supplied by configuration.
func AdminRolesFromConfigFile(path, override string) []string {
	roles := AdminRolesFromOverride(override)
	if strings.TrimSpace(path) == "" {
		return roles
	}
	data, err := ReadAdminConfigFile(path)
	if err != nil {
		return roles
	}
	var cfg adminConfigRoles
	if err := json.Unmarshal(data, &cfg); err != nil || len(cfg.AdminRoles) == 0 {
		return roles
	}
	return cfg.AdminRoles
}

// AdminConfigWithSiteURL adds the server's own SITE_URL to an admin config body as `siteUrl`.
//
// The site URL is a fact about the running server, not about the pushed schema, so it is read at
// request time rather than written by a push. It travels only on the admin-only studio config
// route and never on the public auth settings. A body that is not a JSON object, and an empty
// site URL, leave the body untouched.
func AdminConfigWithSiteURL(body []byte, siteURL string) []byte {
	siteURL = strings.TrimSpace(siteURL)
	if siteURL == "" {
		return body
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(body, &config); err != nil || config == nil {
		return body
	}
	// Neither marshal can fail: a string always encodes, and every value in config is JSON that was
	// just decoded, so the map re-encodes.
	config["siteUrl"], _ = json.Marshal(siteURL)
	merged, _ := json.Marshal(config)
	return merged
}

// adminRoles is the claim roles that count as Studio admin for this request. A push records them
// in the admin config, and on a managed gateway the database is the only place that copy exists,
// so it is read per request (the stored reader caches briefly) and wins over the roles resolved at
// boot from the file, the environment and the defaults. Any failure to read or parse leaves those.
func (c Config) adminRoles(ctx context.Context) []string {
	if c.StoredAdminConfig == nil {
		return c.AdminRoles
	}
	body, err := ResolveAdminConfig(ctx, c.StoredAdminConfig, c.AdminConfigPath)
	if err != nil {
		return c.AdminRoles
	}
	var cfg adminConfigRoles
	if err := json.Unmarshal(body, &cfg); err != nil || len(cfg.AdminRoles) == 0 {
		return c.AdminRoles
	}
	return cfg.AdminRoles
}

package spec

import "regexp"

// compileTenant anchors a tenant pattern at both ends, so it must match the whole tenant.
func compileTenant(pattern string) (*regexp.Regexp, error) {
	return regexp.Compile(`^(?:` + pattern + `)$`)
}

// TenantMatcher is the integration's anchored tenant pattern, or nil when it sets none. A set built
// by FromManifest carries the compiled pattern, so this costs nothing per call; a hand-built
// Integration compiles it on the way.
func (it Integration) TenantMatcher() (*regexp.Regexp, error) {
	if it.TenantPattern == "" {
		return nil, nil
	}
	if it.tenantRe != nil {
		return it.tenantRe, nil
	}
	return compileTenant(it.TenantPattern)
}

// withTenantMatcher returns the integration with its tenant pattern compiled once. It runs only on
// an integration that passed Validate, which already compiled the same pattern, so it cannot fail:
// wrapping a valid expression in a group and two anchors is always valid.
func (it Integration) withTenantMatcher() Integration {
	if it.TenantPattern != "" {
		it.tenantRe = regexp.MustCompile(`^(?:` + it.TenantPattern + `)$`)
	}
	return it
}

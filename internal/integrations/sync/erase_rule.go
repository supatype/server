package sync

import (
	"errors"
	"fmt"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// checkErasureGuards refuses a body that lacks a required path or has a forbidden one. The topic
// header is not signed, so these paths are what stops the signed body of one topic being passed off
// as another. A required path holding null counts as missing, because null names nobody; a forbidden
// path holding null still counts as present, so the check fails closed.
func checkErasureGuards(rule spec.ErasureRule, body any) error {
	for _, path := range rule.Requires {
		if v, ok := spec.Get(body, path); !ok || v == nil {
			return fmt.Errorf("refused: the erasure topic requires %q in the body and it is missing", path)
		}
	}
	for _, path := range rule.Forbids {
		if _, ok := spec.Get(body, path); ok {
			return fmt.Errorf("refused: the erasure topic forbids %q in the body and it is present", path)
		}
	}
	return nil
}

// erasureTenant is the tenant an erasure runs for. Without tenant.body it is the event's tenant,
// which an unsigned header tenant may not be (decision 15). With it, the tenant is the signed body's
// value, and a tenant that also came from a header must be the same.
func erasureTenant(it spec.Integration, ev store.Event, rule spec.ErasureRule, body any) (string, error) {
	if rule.Tenant == nil {
		if it.Events.Tenant != nil && it.Events.Tenant.Unsigned {
			return "", errUnsignedErasure
		}
		return ev.Tenant, nil
	}
	tenant, err := bodyTenant(it, rule.Tenant.Body, body)
	if err != nil {
		return "", err
	}
	if header := it.Events.Tenant; header != nil && header.Header != "" && ev.Tenant != tenant {
		return "", errors.New("refused: the tenant in the event header does not match the tenant in the signed body")
	}
	return tenant, nil
}

// bodyTenant reads the tenant at path in the signed body. It must be a non-empty string that matches
// the integration's tenant pattern. The value is never put in the error.
func bodyTenant(it spec.Integration, path string, body any) (string, error) {
	v, _ := spec.Get(body, path)
	tenant, ok := v.(string)
	if !ok || tenant == "" {
		return "", fmt.Errorf("refused: tenant.body %q is missing or not a non-empty string in the body", path)
	}
	re, err := it.TenantMatcher()
	if err != nil {
		return "", fmt.Errorf("refused: the tenant pattern of integration %q does not compile", it.Name)
	}
	if re != nil && !re.MatchString(tenant) {
		return "", fmt.Errorf("refused: tenant.body %q does not match the integration's tenant pattern", path)
	}
	return tenant, nil
}

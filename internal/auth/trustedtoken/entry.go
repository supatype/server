package trustedtoken

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/supatype/server/internal/conf"
)

// entry is a configured issuer prepared for checking: its patterns are compiled and its dotted
// paths are split once, when the Verifier is built, so a token check does no parsing of the
// configuration. The embedded conf entry is plain data.
type entry struct {
	conf.TrustedTokenIssuer
	issuerRe *regexp.Regexp
	// tenantRe and tenantPath are set only when the entry names a tenant field.
	tenantRe   *regexp.Regexp
	tenantPath []string
	subject    []subjectField
	claims     []claimTarget
}

// subjectField is one field of the identity, in the order the entry lists them.
type subjectField struct {
	path []string
	// isTenant marks the tenant field when it is also listed as a subject field: the tenant leads
	// the identity key on its own, so it is not repeated.
	isTenant bool
}

// claimTarget is one mapped claim: the metadata map and key it is written to, and where it is read.
type claimTarget struct {
	appMetadata bool
	key         string
	path        []string
}

// compileEntry prepares one configured entry. An entry that does not compile is an error, never an
// entry that matches loosely.
func compileEntry(src conf.TrustedTokenIssuer) (*entry, error) {
	issuerRe, err := conf.CompileIssuerPattern(src.Issuer)
	if err != nil {
		return nil, fmt.Errorf("entry %q: %w", src.Name, err)
	}
	e := &entry{TrustedTokenIssuer: src, issuerRe: issuerRe}
	if src.Tenant != "" {
		if e.tenantRe, err = conf.CompileTenantPattern(src.TenantPattern); err != nil {
			return nil, fmt.Errorf("entry %q: %w", src.Name, err)
		}
		e.tenantPath = splitPath(src.Tenant)
	}
	for _, p := range src.Subject {
		e.subject = append(e.subject, subjectField{path: splitPath(p), isTenant: src.Tenant != "" && p == src.Tenant})
	}
	for target, source := range src.Claims {
		area, key, _ := strings.Cut(target, ".")
		e.claims = append(e.claims, claimTarget{appMetadata: area == "app_metadata", key: key, path: splitPath(source)})
	}
	return e, nil
}

func splitPath(p string) []string { return strings.Split(p, ".") }

package mcpserver

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/supatype/server/internal/modes"
)

// Tenant is the project a request is for.
type Tenant string

// ErrNoTenant and ErrBadTenant are what resolving a request's project can fail with.
var (
	ErrNoTenant  = errors.New("no project named: the X-Supatype-Tenant header is required")
	ErrBadTenant = errors.New("the X-Supatype-Tenant header is not a project reference")
)

// tenantRef is what a project reference looks like. Anything else is refused
// before it is put into a URL.
var tenantRef = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// TenantPlaceholder is where a URL template puts the project reference.
const TenantPlaceholder = "{tenant}"

// projectHeader is the header Kong's supatype-project-header plugin sets to the
// project it resolved from the route. The gateway does not read it today, but it
// is one of the headers Kong sets for a tenant, so it travels with them.
const projectHeader = "X-Supatype-Project"

// forwardedHeaders are every header Kong sets for a tenant: the reference, its
// signature (an HMAC of the reference alone, so it holds on any path of the same
// gateway) and the project header. They go to the gateway on every call made for
// the request, which is how the gateway knows the call came through Kong for its
// own tenant.
var forwardedHeaders = []string{modes.TenantHeader, modes.TenantSigHeader, projectHeader}

// Project is where one project's calls go and what its tokens must name. It is
// built from the tenant a request claims before anything has verified that
// claim, so building it does nothing but string work: no lookup and no call.
type Project struct {
	Tenant Tenant
	// Origin is the project's public API origin, for example
	// https://abc.supatype.io, with no trailing slash.
	Origin string
	// Gateway is the project's gateway, which verifies tokens and serves data.
	Gateway string
}

// Resource is the project's MCP resource identifier: a token is accepted only
// when its audience holds it (RFC 8707).
func (p Project) Resource() string { return p.Origin + MCPPath }

// Issuer is the project's own supatype-auth, the only issuer accepted.
func (p Project) Issuer() string { return p.Origin + "/auth/v1" }

// MetadataURL is the Protected Resource Metadata URL for Resource, built the way
// RFC 9728 section 3.1 says: the well-known segment goes between the host and
// the resource's own path.
func (p Project) MetadataURL() string {
	u, err := url.Parse(p.Resource())
	if err != nil {
		return ""
	}
	u.Path = metadataPath + strings.TrimRight(u.Path, "/")
	return u.String()
}

// Tenancy names the project a request is for.
type Tenancy interface {
	Project(r *http.Request) (Project, error)
}

// FixedTenancy serves one project whatever a caller sends, for a deployment
// that has exactly one.
type FixedTenancy Project

// Project always returns the configured project.
func (f FixedTenancy) Project(*http.Request) (Project, error) { return Project(f), nil }

// HeaderTenancy reads the project from the tenant header Kong sets and fills
// the URL templates with it. The header is only a claim until the project's
// gateway has checked the signature Kong put beside it, which the verify call
// does before anything is done for the project.
type HeaderTenancy struct {
	OriginTemplate  string
	GatewayTemplate string
}

// Project returns the project the header names, or why it is unusable.
func (h HeaderTenancy) Project(r *http.Request) (Project, error) {
	ref := r.Header.Get(modes.TenantHeader)
	if ref == "" {
		return Project{}, ErrNoTenant
	}
	if !tenantRef.MatchString(ref) {
		return Project{}, ErrBadTenant
	}
	return Project{
		Tenant:  Tenant(ref),
		Origin:  fillTemplate(h.OriginTemplate, ref),
		Gateway: fillTemplate(h.GatewayTemplate, ref),
	}, nil
}

func fillTemplate(template, ref string) string {
	return strings.TrimRight(strings.ReplaceAll(template, TenantPlaceholder, ref), "/")
}

// tenantHeadersOf copies the Kong tenant headers a request carries.
func tenantHeadersOf(r *http.Request) http.Header {
	out := http.Header{}
	for _, name := range forwardedHeaders {
		if v := r.Header.Get(name); v != "" {
			out.Set(name, v)
		}
	}
	return out
}

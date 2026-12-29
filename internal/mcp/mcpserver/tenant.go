package mcpserver

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/origins"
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
	// Origin is the origin the request arrived on, for example
	// https://abc.supatype.io or a verified custom domain, with no trailing
	// slash. The MCP resource is built from it.
	Origin string
	// Issuer is the project's own auth server, for example
	// https://abc.supatype.io/auth/v1. It comes from the project's configuration,
	// never from the request host: it is the one issuer the project's tokens carry
	// on every domain. The address a client signs in at can be a custom domain's.
	Issuer string
	// Gateway is the project's gateway, which verifies tokens and serves data.
	Gateway string
	// Hosts are the origins besides the platform origin the project answers on (its verified custom
	// domains), comma separated: the same list the auth server's allowed resources carry. It is a string
	// so a Project stays comparable. A request on any other host is treated as arriving on the platform
	// origin.
	Hosts string
	// Fixed is set by FixedTenancy: the project is the deployment's own, so the tenant headers sent to
	// the gateway name it and nothing a caller put in the request.
	Fixed bool
}

// Resource is the project's MCP resource identifier: a token is accepted only
// when its audience holds it (RFC 8707).
func (p Project) Resource() string { return p.Origin + MCPPath }

// OnPlatformHost reports whether the request arrived on the project's platform
// host, the host its Issuer is on, and not on a custom domain. The Studio MCP
// answers only there.
func (p Project) OnPlatformHost() bool {
	return hostOf(p.Origin) != "" && hostOf(p.Origin) == hostOf(p.Issuer)
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

// issuerOf is the issuer of the project whose platform origin is origin.
func issuerOf(origin string) string { return origin + "/auth/v1" }

// requestOrigin is the origin the request arrived on: the host the client used with the scheme of the
// platform origin, when that origin is the platform origin or one of the project's own hosts. Any
// other host, and a host that is not a bare host name, falls back to the platform origin, so the
// Host header can never pick which audience a token is checked against. Origins are normalised
// before they are compared.
func requestOrigin(r *http.Request, platformOrigin, hosts string) string {
	platform, ok := origins.Origin(platformOrigin)
	if !ok || r.Host == "" {
		return platformOrigin
	}
	o, err := url.Parse(schemeOf(platform) + "://" + r.Host)
	if err != nil || o.Host == "" || o.User != nil || o.Path != "" || o.RawQuery != "" {
		return platformOrigin
	}
	got, ok := origins.Origin(o.String())
	if !ok {
		return platformOrigin
	}
	if got == platform || origins.Has(origins.Set(splitHosts(hosts)), got) {
		return got
	}
	return platformOrigin
}

// splitHosts is a Hosts list as its entries.
func splitHosts(hosts string) []string {
	return strings.FieldsFunc(hosts, func(r rune) bool { return r == ',' || r == ' ' })
}

// JoinHosts is the Hosts value for these origins.
func JoinHosts(hosts ...string) string { return strings.Join(hosts, ",") }

// MetadataURL is the Protected Resource Metadata URL for Resource, built the way
// RFC 9728 section 3.1 says: the well-known segment goes between the host and
// the resource's own path.
func (p Project) MetadataURL() string { return MetadataURLFor(p.Resource()) }

// MetadataURLFor is the Protected Resource Metadata URL of any resource, built the way RFC 9728
// section 3.1 says. It is empty when the resource is not a URL.
func MetadataURLFor(resource string) string {
	u, err := url.Parse(resource)
	if err != nil {
		return ""
	}
	u.Path = MetadataPath + strings.TrimRight(u.Path, "/")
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
func (f FixedTenancy) Project(r *http.Request) (Project, error) {
	p := Project(f)
	p.Fixed = true
	if p.Issuer == "" {
		p.Issuer = issuerOf(p.Origin)
	}
	p.Origin = requestOrigin(r, p.Origin, p.Hosts)
	return p, nil
}

// HeaderTenancy reads the project from the tenant header Kong sets and fills
// the URL templates with it. The header is only a claim until the project's
// gateway has checked the signature Kong put beside it, which the verify call
// does before anything is done for the project.
type HeaderTenancy struct {
	OriginTemplate  string
	GatewayTemplate string
	// Hosts returns the origins besides the platform origin a project answers on, as Project.Hosts
	// has them. Nil means the platform origin alone.
	Hosts func(Tenant) string
	// RequestHosts, when set, also returns origins for a request that did not arrive on the platform
	// host, given the request and the project's gateway (for a source that asks it). Its answer is added
	// to Hosts. It is never called for a request on the platform host.
	RequestHosts func(r *http.Request, tenant Tenant, gateway string) string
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
	platform := fillTemplate(h.OriginTemplate, ref)
	var hosts string
	if h.Hosts != nil {
		hosts = h.Hosts(Tenant(ref))
	}
	gateway := fillTemplate(h.GatewayTemplate, ref)
	if h.RequestHosts != nil && !arrivedOn(r, platform) {
		hosts = joinNonEmpty(hosts, h.RequestHosts(r, Tenant(ref), gateway))
	}
	return Project{
		Tenant:  Tenant(ref),
		Origin:  requestOrigin(r, platform, hosts),
		Issuer:  issuerOf(platform),
		Gateway: gateway,
		Hosts:   hosts,
	}, nil
}

// arrivedOn reports whether the request's host is the platform origin's, which needs no list of
// hosts to be recognised.
func arrivedOn(r *http.Request, platformOrigin string) bool {
	platform, ok := origins.Origin(platformOrigin)
	if !ok {
		return false
	}
	got, ok := origins.Origin(schemeOf(platform) + "://" + r.Host)
	return ok && got == platform
}

// schemeOf is the scheme of a normalised origin, which origins.Origin always writes as scheme://host.
func schemeOf(origin string) string {
	scheme, _, _ := strings.Cut(origin, "://")
	return scheme
}

func joinNonEmpty(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return JoinHosts(kept...)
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

// OwnsOrigin reports whether Origin is the platform origin (the issuer's) or one of the project's
// listed hosts. A Project built by a Tenancy always does; the check keeps a token from being judged
// against an audience built from an origin that is neither.
func (p Project) OwnsOrigin() bool {
	o, ok := origins.Origin(p.Origin)
	if !ok {
		return false
	}
	if platform, ok := origins.Origin(p.Issuer); ok && platform == o {
		return true
	}
	return origins.Has(origins.Set(splitHosts(p.Hosts)), o)
}

// tenantHeadersFor is the tenant headers to send the gateway for a call made for project p. Under
// header tenancy they are the ones Kong set on the request. Under FixedTenancy no Kong stands in front
// of this service, so whatever the caller sent is caller-controlled: it is not forwarded, and the
// configured tenant is sent instead (nothing when none is configured). Forwarding it let an end user
// name another tenant to the gateway, and the one fixed gateway key proves any tenant.
func tenantHeadersFor(p Project, r *http.Request) http.Header {
	if !p.Fixed {
		return tenantHeadersOf(r)
	}
	out := http.Header{}
	if p.Tenant != "" {
		out.Set(modes.TenantHeader, string(p.Tenant))
	}
	return out
}

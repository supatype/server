package connections

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"strings"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/origins"
)

// maxSiteAddress bounds the address a person gives for their site.
const maxSiteAddress = 2 << 10

var (
	errSiteAddress       = errors.New("connections: not the address of a site")
	errSiteAddressNeeded = errors.New("connections: this integration needs the address of the project's site")
)

// siteAddress reads the address of a site as a person types it: shop.example.com is taken as https.
// A path is kept, for a site that lives under one. Anything that is not part of an address people
// can be sent to is refused, rather than dropped and guessed at.
func siteAddress(typed string) (string, error) {
	typed = strings.TrimSpace(typed)
	if typed == "" || len(typed) > maxSiteAddress {
		return "", errSiteAddress
	}
	if !strings.Contains(typed, "://") {
		typed = "https://" + typed
	}
	address, ok := origins.Resource(typed)
	if !ok {
		return "", errSiteAddress
	}
	if u, err := url.Parse(address); err != nil || !isSiteHost(u.Hostname()) {
		return "", errSiteAddress
	}
	return address, nil
}

// isSiteHost takes localhost, an address or a name with a dot in it, so a stray word is not a site.
func isSiteHost(host string) bool {
	if host == "localhost" {
		return true
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	return strings.Contains(strings.Trim(host, "."), ".") && !strings.ContainsAny(host, " \\<>\"'")
}

// changeSite keeps a new site address for a connection that has a key.
func (p *PastedKeys) changeSite(ctx context.Context, integration string, conn spec.Connection, typed string) error {
	if !conn.SiteAddress {
		return ErrNotPasted
	}
	address, err := siteAddress(typed)
	if err != nil {
		return err
	}
	changed, err := p.m.store.SetSiteAddress(ctx, integration, noTenant, address)
	if err == nil && !changed {
		return ErrNoConnection
	}
	return err
}

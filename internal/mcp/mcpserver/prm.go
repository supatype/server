package mcpserver

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// ProtectedResourceMetadata is the document RFC 9728 has a client fetch to learn
// which authorization server to use for this project's MCP resource, and which
// scopes to ask for. Without a list a client falls back to the authorization
// server's own, which names the app MCP scopes this resource refuses.
func (p Project) ProtectedResourceMetadata() *oauthex.ProtectedResourceMetadata {
	return &oauthex.ProtectedResourceMetadata{
		Resource:               p.Resource(),
		AuthorizationServers:   []string{p.Issuer},
		ScopesSupported:        StudioScopes(),
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "Supatype project MCP",
	}
}

// registerMetadata serves the metadata at the bare well-known path and at the
// path-suffixed one the MCP specification describes. Under header tenancy each
// project gets its own document, from the tenant header and no token: the
// document is public and names only URLs built from the reference.
func registerMetadata(mux *http.ServeMux, tenancy Tenancy) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := tenancy.Project(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_tenant", err.Error())
			return
		}
		if !p.OnPlatformHost() {
			http.NotFound(w, r)
			return
		}
		auth.ProtectedResourceMetadataHandler(p.ProtectedResourceMetadata()).ServeHTTP(w, r)
	})
	mux.Handle(metadataPath, h)
	mux.Handle(metadataPath+MCPPath, h)
}

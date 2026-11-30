package oauthserver

import (
	"fmt"

	"github.com/supatype/server/internal/origins"
)

// checkAppResourceHost refuses an app MCP resource on a host that is not one of the project's own:
// the origins of the allow-list (the platform host and each verified custom domain), or, when the
// list is empty, the project's own public origin. Without it a third party's MCP server could name
// this auth server, collect a token whose audience is its own address, and replay it there. Other
// resources are not judged here.
func checkAppResourceHost(resource string, allowed []string, ownURL string) error {
	if !isAppMCPResource(resource) {
		return nil
	}
	var set map[string]struct{}
	if len(allowed) == 0 {
		set = origins.Set(nil, ownURL)
	} else {
		set = origins.Set(allowed)
	}
	if origins.Has(set, resource) {
		return nil
	}
	return &authorizeError{
		code:    oAuth2ErrorInvalidTarget,
		message: fmt.Sprintf("resource %q is not on one of this project's hosts", resource),
	}
}

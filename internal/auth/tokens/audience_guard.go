package tokens

import (
	"github.com/gofrs/uuid"

	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/conf"
)

// RequireResourceAudience is the last check before an access token is built. On an instance with a
// resource policy, a session opened by an OAuth client must name a resource other than the user
// audience, because the user audience is accepted by the gateway, the auth API and PostgREST. It
// backs the authorize endpoint, which refuses such requests first, so a session that slipped past it
// (an older row, a code path added later) fails here instead of receiving a user token. Sessions
// that are not an OAuth client's, and instances with no policy, are untouched.
func RequireResourceAudience(cfg *conf.OAuthServerConfiguration, userAud string, clientID *uuid.UUID, resource *string) error {
	if !cfg.HasResourcePolicy() || clientID == nil || *clientID == uuid.Nil {
		return nil
	}
	if resource == nil || *resource == "" || *resource == userAud {
		return apierrors.NewOAuthError("invalid_target", "this server issues OAuth client tokens only for an allowed resource")
	}
	return nil
}

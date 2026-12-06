package mcpserver

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/supatype/server/internal/auth/models"
)

// StudioScopes are the scopes the Studio MCP tells a client to ask for. They are the ones the
// authorization server accepts for any resource that is not the app MCP, so a client that asks for
// them is never refused. openid is left out: asking for it makes the token endpoint mint an ID token,
// which an HS256 project cannot sign, and the service never reads one.
func StudioScopes() []string { return models.ResourceScopesWithoutIDToken() }

// Challenge is the WWW-Authenticate value of a 401: where the resource's metadata is, and, when
// scopes is not empty, which scopes to ask for (MCP authorization, "Protected Resource Metadata").
func Challenge(metadataURL string, scopes []string) string {
	c := fmt.Sprintf("Bearer resource_metadata=%q", metadataURL)
	if len(scopes) > 0 {
		c += fmt.Sprintf(", scope=%q", strings.Join(scopes, " "))
	}
	return c
}

// NameScopesInChallenge adds scope to the challenge the bearer check puts on a 401. The SDK only
// writes a scope parameter for scopes it also requires of the token, and a token is not required to
// carry the scopes a client is told to ask for, so the parameter is added here.
func NameScopesInChallenge(scopes []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&scopeChallengeWriter{ResponseWriter: w, scopes: scopes}, r)
	})
}

type scopeChallengeWriter struct {
	http.ResponseWriter
	scopes []string
}

func (w *scopeChallengeWriter) WriteHeader(code int) {
	h := w.Header()
	// A challenge that already names its scopes (the refusal after the gateway check) is left alone.
	current := h.Get("WWW-Authenticate")
	if code == http.StatusUnauthorized && current != "" && !strings.Contains(current, "scope=") && len(w.scopes) > 0 {
		h.Set("WWW-Authenticate", current+fmt.Sprintf(", scope=%q", strings.Join(w.scopes, " ")))
	}
	w.ResponseWriter.WriteHeader(code)
}

// Flush keeps streaming responses working through the wrapper.
func (w *scopeChallengeWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *scopeChallengeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

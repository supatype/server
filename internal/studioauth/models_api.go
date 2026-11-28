package studioauth

import (
	"net/http"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/utilities"
)

// ModelsHandler serves GET /studio/models: the model summaries `supatype push` recorded
// in this project's route manifest, for the project MCP service, which has no schema file.
//
// Read-only, and behind the same Studio sign-in as /studio/schema, with the same Read
// requirement as any other read of project content. The manifest is the one the request
// resolves to, so a managed gateway answers from its tenant's manifest and a standalone
// one from the file. `{}` when the project has none.
func ModelsHandler(c Config, manifestFor func(*http.Request) *proxy.RouteManifest) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			WriteErrorBody(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		result := ResolveAccess(req, c)
		if !result.Allowed {
			writeRefusal(w, result)
			return
		}
		if !permissionsOf(result).Read {
			WriteErrorBody(w, http.StatusForbidden, "Your Studio role cannot read project content")
			return
		}
		models := map[string]proxy.ModelMeta{}
		if m := manifestFor(req); m != nil && m.Models != nil {
			models = m.Models
		}
		utilities.WriteJSON(w, http.StatusOK, models)
	}
}

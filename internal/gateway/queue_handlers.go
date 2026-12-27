// A queue handler's function is the server's to call: it trusts the messages it is given. An outside
// caller reaches it only with the service role key. The dispatcher calls the functions worker directly,
// so it does not pass here.

package gateway

import (
	"net/http"
	"net/url"
	"slices"

	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/schedules"
	"github.com/supatype/server/internal/utilities"
)

// guardQueueHandlers refuses an outside call to a queue handler in front of the invocation proxy. Both
// readings of the path are judged: the escaped one the worker is sent, and the decoded one.
func guardQueueHandlers(serviceRoleKey string, handlers *schedules.Service, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refusesHandlerCall(r, serviceRoleKey, handlers, workerFunctionNames(r.URL)...) {
			writeHandlerRefusal(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// refusesHandlerCall reports whether r, without the service role key, would call a queue handler.
func refusesHandlerCall(r *http.Request, serviceRoleKey string, handlers *schedules.Service, names ...string) bool {
	if modes.ServiceRoleBearer(r, serviceRoleKey) {
		return false
	}
	return slices.ContainsFunc(names, func(name string) bool {
		return handlers.IsQueueHandler(r.Context(), name)
	})
}

func workerFunctionNames(u *url.URL) []string {
	return []string{workerSegment(u.EscapedPath()), workerSegment(u.Path)}
}

func writeHandlerRefusal(w http.ResponseWriter) {
	utilities.WriteJSON(w, http.StatusForbidden, map[string]string{
		"code":    "queue_handler",
		"message": "This function works a queue and can be called only with the service role key.",
	})
}

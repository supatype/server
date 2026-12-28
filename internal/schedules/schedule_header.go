package schedules

import (
	"net/http"
	"strings"
)

// StripScheduleHeader removes ScheduleHeader from every request the server is sent, however it is
// spelled, before anything can forward it to a function. The server's own calls go straight to the
// functions worker and never pass here, so a function that receives the header received it from them.
func StripScheduleHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name := range r.Header {
			// An underscore is read as a hyphen by some servers on the way, so it is one here.
			if strings.EqualFold(strings.ReplaceAll(name, "_", "-"), ScheduleHeader) {
				delete(r.Header, name)
			}
		}
		next.ServeHTTP(w, r)
	})
}

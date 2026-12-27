package static

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// AnyAncestor lets any page frame the site. It is honoured only when written explicitly.
const AnyAncestor = "*"

// frameOrigin is an origin as the frame-ancestors directive may carry it: a lower-case http or https
// scheme, a host of plain host characters and an optional port. Anything else would be read as another
// source, or as the start of another directive, so it never reaches the header.
var frameOrigin = regexp.MustCompile(`^https?://[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)

// ValidFrameAncestor reports whether entry may be named as a page allowed to frame the site.
func ValidFrameAncestor(entry string) bool {
	return entry == AnyAncestor || frameOrigin.MatchString(entry)
}

// SecurityHeaders gives every answer of next `X-Content-Type-Options: nosniff` and, when ancestors is
// not nil, a Content-Security-Policy naming the pages that may frame the site: its own and the
// origins ancestors returns.
//
// ancestors is read on each request, so a list that changes applies without a new deployment. The
// policy goes on every answer and not only on HTML: a 304 carries no content type, and a browser that
// revalidates a cached page keeps the policy it stored unless the 304 replaces it.
//
// X-Frame-Options is not sent. It cannot name a second origin, and browsers ignore it beside
// frame-ancestors.
func SecurityHeaders(next http.Handler, ancestors func() []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if ancestors != nil {
			w.Header().Set("Content-Security-Policy", framePolicy(ancestors()))
		}
		next.ServeHTTP(w, r)
	})
}

// framePolicy is the frame-ancestors directive for the site's own origin and origins. An entry that is
// not an origin is left out, which narrows the list and never widens it.
func framePolicy(origins []string) string {
	if slices.Contains(origins, AnyAncestor) {
		return "frame-ancestors *"
	}
	sources := []string{"'self'"}
	for _, origin := range origins {
		if frameOrigin.MatchString(origin) && !slices.Contains(sources, origin) {
			sources = append(sources, origin)
		}
	}
	return "frame-ancestors " + strings.Join(sources, " ")
}

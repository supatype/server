package gateway

import (
	"net/http"
	"testing"
)

// The storage service routes on the path as written, so what matters is what it receives: a keyless
// request reaches it only as a read of one public object.
func TestAKeylessRequestReachesStorageOnlyAsAPublicRead(t *testing.T) {
	r := newRig(t, "managed")
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := r.do(method, "/storage/v1/object/public/media/dir/a%20b.png?width=10", withTenant)
		got, ok := r.lastHit()
		if rec.Code != http.StatusOK || !ok || got.upstream != "storage" || got.requestURI != "/object/public/media/dir/a%20b.png?width=10" {
			t.Fatalf("%s public read = %d, upstream %q saw %q", method, rec.Code, got.upstream, got.requestURI)
		}
	}

	unkeyed := func(method, target string) {
		t.Helper()
		before := len(r.hits)
		r.do(method, target, withTenant)
		if len(r.hits) != before {
			last, _ := r.lastHit()
			t.Errorf("%s %s reached %s as %q without a key", method, target, last.upstream, last.requestURI)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		unkeyed(method, "/storage/v1/object/public/media/a.png")
	}
	prefixes := []string{"/storage/v1/", "//storage/v1/", "/storage//v1/", "/storage/v1//", "/storage/v1/./", "/x/../storage/v1/", "/storage%2Fv1/"}
	tails := []string{
		"object/public/../list/media", "object/public/media/../../media/a", "object/public/media/..%2F..%2Fa",
		"object/public/%2e%2e/a", "object/public//media/a", "object/public/media/a/", "object/public%2Fmedia/a",
		"object%2Fpublic/media/a", "object/PUBLIC/media/a", "object/public/media",
	}
	for _, prefix := range prefixes {
		for _, tail := range tails {
			unkeyed(http.MethodGet, prefix+tail)
		}
	}
}

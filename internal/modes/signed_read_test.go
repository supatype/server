package modes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/supatype/server/internal/jwtsecret"
)

func unkeyedStatus(method, target string) int {
	h := APIKeyMiddleware(jwtsecret.Just(testSecret), okHandler())
	return serve(h, httptest.NewRequest(method, target, nil)).Code
}

// A signed URL is loaded by <img src> and plain links, which send no header: its token is the
// credential, so reading through one needs no API key.
func TestASignedReadNeedsNoAPIKey(t *testing.T) {
	targets := []string{
		"/storage/v1/object/sign/docs/a.png?token=t",
		"/storage/v1/object/sign/docs/folder/a.png?token=t&download=1",
		"/storage/v1/object/sign/docs/my%20file%3F%23%25.png?token=t",
		"/storage/v1/object/sign/docs/%252e%252e?token=t",
		"/storage/v1/object/sign/docs/a%5Cb.txt?token=t",
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, target := range targets {
			if code := unkeyedStatus(method, target); code != http.StatusOK {
				t.Errorf("%s %s = %d, want it let through", method, target, code)
			}
		}
	}
}

// Everything that is not exactly a read of one object through a token keeps needing a key.
func TestOnlyASignedReadIsLetThroughWithoutAKey(t *testing.T) {
	const signed = "/storage/v1/object/sign/docs/a.png?token=t"
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodTrace} {
		if code := unkeyedStatus(method, signed); code != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want 401", method, signed, code)
		}
	}
	targets := []string{
		// No token, an empty one, or more than one.
		"/storage/v1/object/sign/docs/a.png",
		"/storage/v1/object/sign/docs/a.png?token=",
		"/storage/v1/object/sign/docs/a.png?token=&token=t",
		"/storage/v1/object/sign/docs/a.png?token=t&token=u",
		"/storage/v1/object/sign/docs/a.png?Token=t",
		// Not a bucket and an object.
		"/storage/v1/object/sign?token=t",
		"/storage/v1/object/sign/?token=t",
		"/storage/v1/object/sign/docs?token=t",
		"/storage/v1/object/sign/docs/?token=t",
		"/storage/v1/object/sign//a.png?token=t",
		"/storage/v1/object/sign/docs/a.png/?token=t",
		"/storage/v1/object/sign/docs//a.png?token=t",
		// Steps through folders, written plainly or escaped.
		"/storage/v1/object/sign/../docs/a.png?token=t",
		"/storage/v1/object/sign/docs/../../list/docs?token=t",
		"/storage/v1/object/sign/docs/./a.png?token=t",
		"/storage/v1/object/sign/docs/%2e%2e/a.png?token=t",
		"/storage/v1/object/sign/docs/.%2E/a.png?token=t",
		"/storage/v1/object/sign/docs/..%2F..%2Fauthenticated%2Fdocs%2Fa.png?token=t",
		"/storage/v1/object/sign/docs%2Fa.png/b?token=t",
		"/storage/v1/object/sign/docs/a%5C..%5Cb?token=t",
		// Another spelling of the prefix.
		"/storage/v1/object/Sign/docs/a.png?token=t",
		"/storage/v1/object%2Fsign/docs/a.png?token=t",
		"/storage/v1/object/%73ign/docs/a.png?token=t",
		"/storage/v1/object/signx/docs/a.png?token=t",
		"/storage/v1/object/docs/a.png?token=t",
		"/storage/v1/object/authenticated/docs/a.png?token=t",
		"/storage/v1/object/list/docs?token=t",
		"/storage/v1/bucket?token=t",
		"/rest/v1/object/sign/docs/a.png?token=t",
	}
	for _, target := range targets {
		if code := unkeyedStatus(http.MethodGet, target); code != http.StatusUnauthorized {
			t.Errorf("GET %s = %d, want 401", target, code)
		}
	}
}

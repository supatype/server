package modes

import (
	"net/http"
	"testing"
)

// A public object is loaded by <img src> and plain links, which send no header.
func TestAPublicReadNeedsNoAPIKey(t *testing.T) {
	targets := []string{
		"/storage/v1/object/public/media/logo.png",
		"/storage/v1/object/public/media/folder/a.png?width=100&format=webp&download",
		"/storage/v1/object/public/media/my%20file%3F%23%25.png",
		"/storage/v1/object/public/media/%252e%252e",
		// The one leading "/" a client may write before a name, which storage strips.
		"/storage/v1/object/public/media//folder/a.png",
		// A backslash is a character of a name.
		"/storage/v1/object/public/media/a%5Cb.txt",
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, target := range targets {
			if code := unkeyedStatus(method, target); code != http.StatusOK {
				t.Errorf("%s %s = %d, want it let through", method, target, code)
			}
		}
	}
}

// Everything that is not exactly a read of one public object keeps needing a key.
func TestOnlyAPublicReadIsLetThroughWithoutAKey(t *testing.T) {
	const public = "/storage/v1/object/public/media/logo.png"
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodTrace} {
		if code := unkeyedStatus(method, public); code != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want 401", method, public, code)
		}
	}
	targets := []string{
		// Not a bucket and an object.
		"/storage/v1/object/public/",
		"/storage/v1/object/public/media",
		"/storage/v1/object/public/media/",
		"/storage/v1/object/public//logo.png",
		"/storage/v1/object/public/media///logo.png",
		"/storage/v1/object/public/media/folder//logo.png",
		"/storage/v1/object/public/media/logo.png/",
		// Steps through folders, written plainly or escaped.
		"/storage/v1/object/public/../media/logo.png",
		"/storage/v1/object/public/media/../../list/media",
		"/storage/v1/object/public/media/./logo.png",
		"/storage/v1/object/public/media/%2e%2e/a.png",
		"/storage/v1/object/public/media/.%2E/a.png",
		"/storage/v1/object/public/media/..%2F..%2Fauthenticated%2Fdocs%2Fa.png",
		"/storage/v1/object/public/media/a%5C..%5Cb",
		"/storage/v1/object/public/media/..%5Ca",
		// Another spelling of the prefix.
		"/storage/v1/object/Public/media/logo.png",
		"/storage/v1/object%2Fpublic/media/logo.png",
		"/storage/v1/object/%70ublic/media/logo.png",
		"/storage/v1/object/publicx/media/logo.png",
	}
	for _, target := range targets {
		if code := unkeyedStatus(http.MethodGet, target); code != http.StatusUnauthorized {
			t.Errorf("GET %s = %d, want 401", target, code)
		}
	}
}

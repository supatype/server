package studioctx

import (
	"net/http/httptest"
	"slices"
	"testing"
)

func TestPresentedTokensReadsAnyBearerSpelling(t *testing.T) {
	for _, header := range []string{"Bearer\tabc", "bearer  abc", "BEARER \tabc"} {
		req := httptest.NewRequest("GET", "/rest/v1/posts", nil)
		req.Header.Set("Authorization", header)
		if !slices.Contains(PresentedTokens(req), "abc") {
			t.Errorf("%q: token not found", header)
		}
	}
}

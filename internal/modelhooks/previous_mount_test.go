package modelhooks

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// The gateway mounts the callback with chi's Mount, which routes on the prefix and leaves the
// request's path whole. A hook calls the path exactly as Path minted it, so the handler has to
// accept that path as it arrives. The other tests here strip the prefix by hand before they call
// the handler, which is why they passed while every ctx.previous() through a real server got 403.
func TestPreviousAnswersThePathAsMintedWhenMountedLikeTheGateway(t *testing.T) {
	fake := &fakeRest{rows: ownedRows(1, "alice")}
	cb := callbackFor(t, fake)
	alice := userToken(t, "alice", time.Now().Add(time.Hour))

	router := chi.NewRouter()
	router.Mount(strings.TrimSuffix(PreviousPathPrefix, "/"), cb.Handler())

	path := cb.Path(writeAs(alice), OpUpdate, "posts", "id=eq.1")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, path, nil))

	body := decodePrevious(t, rr)
	if len(body.Rows) != 1 || body.Rows[0]["owner"] != "alice" {
		t.Fatalf("rows = %v, want alice's one row", body.Rows)
	}
}

// A caller that strips the prefix first, as http.StripPrefix does, keeps working.
func TestPreviousAnswersAPathWithThePrefixStripped(t *testing.T) {
	fake := &fakeRest{rows: ownedRows(1, "alice")}
	cb := callbackFor(t, fake)
	alice := userToken(t, "alice", time.Now().Add(time.Hour))

	path := cb.Path(writeAs(alice), OpUpdate, "posts", "id=eq.1")
	stripped := http.StripPrefix(strings.TrimSuffix(PreviousPathPrefix, "/"), cb.Handler())
	rr := httptest.NewRecorder()
	stripped.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, path, nil))

	if body := decodePrevious(t, rr); len(body.Rows) != 1 {
		t.Fatalf("rows = %v, want one row", body.Rows)
	}
}

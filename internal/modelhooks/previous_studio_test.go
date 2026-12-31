package modelhooks

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/studioctx"
)

// studioToken mints the token Studio's proxy forwards for sub: the caller's own identity plus the
// Studio claim at level.
func studioToken(t *testing.T, sub, level string) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": sub, "role": "authenticated", "exp": time.Now().Add(time.Hour).Unix(), studioctx.Claim: level,
	}).SignedString([]byte("test-secret"))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// throughStudio is a write Studio's proxy forwards in process.
func throughStudio(token string) *http.Request {
	req := writeAs(token)
	return req.WithContext(studioctx.WithProxied(req.Context()))
}

// An editor saving in Studio changes rows the app's own update rule keeps from them, because Studio's
// roles decide there. A hook told there were no rows would wave through an edit it exists to refuse.
func TestPreviousReturnsTheRowsAStudioEditorCanChange(t *testing.T) {
	for _, op := range []Operation{OpUpdate, OpDelete} {
		t.Run(string(op), func(t *testing.T) {
			fake := &fakeRest{rows: ownedRows(2, "alice", "bob")}
			cb := callbackFor(t, fake)
			editor := studioToken(t, "editor", "write")

			body := decodePrevious(t, post(t, cb.Handler(), cb.Path(throughStudio(editor), op, "posts", "status=eq.draft")))

			if len(body.Rows) != 4 {
				t.Fatalf("rows = %v, want all four rows the editor's write changes", body.Rows)
			}
			callerRead := fake.calls[0]
			if !strings.Contains(callerRead, "auth=Bearer "+editor) || !strings.Contains(callerRead, "status=eq.draft") {
				t.Errorf("first read = %s, want the editor's own token and the request's filter", callerRead)
			}
			if strings.Contains(callerRead, "can_") {
				t.Errorf("first read = %s, want no app rule: Studio's write skips it", callerRead)
			}
		})
	}
}

// Only a write Studio's proxy forwards, at the level that may change content, skips the app's rule.
func TestPreviousKeepsTheAppRuleForEveryOtherCaller(t *testing.T) {
	cases := map[string]*http.Request{
		"a Studio viewer":                       throughStudio(studioToken(t, "viewer", "read")),
		"a Studio caller acting as themselves":  throughStudio(userToken(t, "editor", time.Now().Add(time.Hour))),
		"a Studio claim from outside the proxy": writeAs(studioToken(t, "editor", "write")),
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			fake := &fakeRest{rows: ownedRows(2, "alice", "bob")}
			cb := callbackFor(t, fake)

			body := decodePrevious(t, post(t, cb.Handler(), cb.Path(req, OpUpdate, "posts", "status=eq.draft")))

			if len(body.Rows) != 0 {
				t.Fatalf("rows = %v, want none: the app's rule allows this caller no row", body.Rows)
			}
			if !strings.Contains(fake.calls[0], "can_update_posts=is.true") {
				t.Errorf("first read = %s, want the app's update rule", fake.calls[0])
			}
		})
	}
}

// The proxy forwards a request with no usable token too. It carries no Studio claim, so the app's rule
// still applies.
func TestStudioWriteRefusesATokenItCannotRead(t *testing.T) {
	for name, token := range map[string]string{"no token": "", "not a JWT": "not-a-token"} {
		t.Run(name, func(t *testing.T) {
			if studioWrite(throughStudio(token)) {
				t.Error("studioWrite = true, want false: nothing says this caller may change content")
			}
		})
	}
}

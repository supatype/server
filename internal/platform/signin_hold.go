package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/platform/mau"
)

// While the project's organisation is held at its monthly active users (Free,
// or a paid plan with its spend cap on, at its allowance), it takes no new
// users until the month ends. Someone already counted this month signs in as
// usual, and so does every open session: a token refresh is not a sign-in and
// is never held.
//
// Who the person is, is only known from the auth server's answer, so a held
// sign-in is served into a buffer and handed over only once the control plane
// says they are counted already. Anyone else gets the limit error and never
// sees the session made for them. A signup is a new user by definition, so it
// is refused before the auth server creates one or sends an email.
//
// Everything fails open: a control plane that cannot answer lets the sign-in
// through, as the tally itself never blocks one.

const (
	// mauLimitCode is the error code a refused sign-in carries.
	mauLimitCode    = "mau_limit_reached"
	mauLimitMessage = "This project's organisation has reached its monthly active user allowance, so new sign-ins are refused" +
		" until next month. People who have signed in this month can still sign in. The project's owner can upgrade," +
		" or turn the spend cap off on the billing page."
)

// signInsHeld reports whether the organisation takes no new users now.
func (g *Gateway) signInsHeld(ctx context.Context) bool {
	if g.holds == nil || g.tenantID == "" {
		return false
	}
	return g.holds.Held(ctx, mau.ProjectRef(g.tenantID))
}

// serveHeldSignIn serves a sign-in while the organisation is held.
func (g *Gateway) serveHeldSignIn(w http.ResponseWriter, r *http.Request, next http.Handler) {
	if r.URL.Path == "/auth/v1/signup" {
		writeMAULimit(w)
		return
	}
	held := &heldResponse{header: http.Header{}, status: http.StatusOK}
	next.ServeHTTP(held, r)
	if held.status < 200 || held.status >= 300 {
		held.replay(w)
		return
	}
	user, ok := userFromBody(held.body.Bytes())
	if ok && !g.countedThisMonth(r.Context(), user) {
		writeMAULimit(w)
		return
	}
	held.replay(w)
	if ok {
		g.tally(user)
	}
}

// countedThisMonth asks the control plane whether the person may sign in while
// the organisation is held. Any failure answers yes.
func (g *Gateway) countedThisMonth(ctx context.Context, user map[string]any) bool {
	projectRef := mau.ProjectRef(g.tenantID)
	hold, err := g.holds.Lookup.SignInHold(ctx, projectRef, mau.DedupeKey(g.salt, projectRef, user))
	if err != nil {
		logrus.WithError(err).Warn("platform: sign-in hold not checked, letting the sign-in through")
		return true
	}
	return !hold.Held || hold.Counted
}

// userFromBody reads the user object out of an auth response body.
func userFromBody(body []byte) (map[string]any, bool) {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return nil, false
	}
	user, _ := payload["user"].(map[string]any)
	return user, user != nil
}

// writeMAULimit answers with the limit error, in the auth server's error shape.
func writeMAULimit(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":       http.StatusPaymentRequired,
		"error_code": mauLimitCode,
		"msg":        mauLimitMessage,
	})
}

// heldResponse keeps a whole response back until it is decided whether the
// caller gets it. Only sign-ins of a held organisation go through it, and an
// auth answer is small.
type heldResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (h *heldResponse) Header() http.Header         { return h.header }
func (h *heldResponse) WriteHeader(status int)      { h.status = status }
func (h *heldResponse) Write(p []byte) (int, error) { return h.body.Write(p) }

// replay hands the kept response to the caller as the auth server wrote it.
func (h *heldResponse) replay(w http.ResponseWriter) {
	for name, values := range h.header {
		w.Header()[name] = values
	}
	w.WriteHeader(h.status)
	_, _ = w.Write(h.body.Bytes())
}

package gateway

import (
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/emaildesigns"
)

func TestTheEmailsAdminAPIIsUnderAdminV1ForTheServiceRoleOnly(t *testing.T) {
	r := newRigWith(t, "dev", nil, []DepsOption{WithEmails(emaildesigns.New(emaildesigns.Deps{}))})
	for _, call := range []struct{ method, target string }{
		{http.MethodGet, "/admin/v1/emails/designs"},
		{http.MethodGet, "/admin/v1/emails/designs/confirmed"},
		{http.MethodPut, "/admin/v1/emails/designs/confirmed/draft"},
		{http.MethodPost, "/admin/v1/emails/designs/confirmed/publish"},
		{http.MethodPost, "/admin/v1/emails/designs/confirmed/versions/1/restore"},
	} {
		if rec := r.do(call.method, call.target, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without the key: status = %d, want 401", call.method, call.target, rec.Code)
		}
	}
	rec := r.do(http.MethodGet, "/admin/v1/emails/designs", asServiceRole)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "declares no emails") {
		t.Fatalf("GET designs: status = %d, body %s, want 503 saying no emails are declared", rec.Code, rec.Body.String())
	}
	if _, reached := r.lastHit(); reached {
		t.Error("an emails admin request reached an upstream; the service answers it itself")
	}
}

func TestTheEmailsServiceHasNoDatabaseOnTheSharedGateway(t *testing.T) {
	cfg := &config.Config{DatabaseURL: "postgres://localhost:1/none"}
	for _, perTenant := range []bool{true, false} {
		if newEmailsService(cfg, nil, perTenant) == nil {
			t.Fatalf("perTenant=%v built no service", perTenant)
		}
	}
}

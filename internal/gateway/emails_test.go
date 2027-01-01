package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/emaildesigns"
	"github.com/supatype/server/internal/emailoutbox"
	"github.com/supatype/server/internal/proxy"
)

func TestTheEmailsAdminAPIIsUnderAdminV1ForTheServiceRoleOnly(t *testing.T) {
	designs := emaildesigns.New(emaildesigns.Deps{})
	r := newRigWith(t, "dev", nil, []DepsOption{WithEmails(designs, emailoutbox.New(emailoutbox.Deps{Designs: designs}))})
	for _, call := range []struct{ method, target string }{
		{http.MethodGet, "/admin/v1/emails/designs"},
		{http.MethodGet, "/admin/v1/emails/designs/confirmed"},
		{http.MethodPut, "/admin/v1/emails/designs/confirmed/draft"},
		{http.MethodPost, "/admin/v1/emails/designs/confirmed/publish"},
		{http.MethodPost, "/admin/v1/emails/designs/confirmed/versions/1/restore"},
		{http.MethodGet, "/admin/v1/emails/deliveries"},
		{http.MethodGet, "/admin/v1/emails/deliveries/00000000-0000-0000-0000-000000000000"},
		{http.MethodPost, "/admin/v1/emails/deliveries/00000000-0000-0000-0000-000000000000/send"},
	} {
		if rec := r.do(call.method, call.target, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without the key: status = %d, want 401", call.method, call.target, rec.Code)
		}
	}
	rec := r.do(http.MethodGet, "/admin/v1/emails/designs", asServiceRole)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "declares no emails") {
		t.Fatalf("GET designs: status = %d, body %s, want 503 saying no emails are declared", rec.Code, rec.Body.String())
	}
	if rec := r.do(http.MethodGet, "/admin/v1/emails/deliveries", asServiceRole); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("GET deliveries: status = %d, body %s, want 503 from the queue", rec.Code, rec.Body.String())
	}
	if _, reached := r.lastHit(); reached {
		t.Error("an emails admin request reached an upstream; the service answers it itself")
	}
}

func TestTheEmailsServiceHasNoDatabaseOnTheSharedGateway(t *testing.T) {
	cfg := &config.Config{DatabaseURL: "postgres://localhost:1/none"}
	declared := func() *proxy.RouteManifest {
		return &proxy.RouteManifest{Emails: proxy.Emails{"bookings": {"confirmed": {Model: "Booking"}}}}
	}
	for perTenant, want := range map[bool]string{true: "no database connection", false: "they are starting"} {
		_, err := newEmailsService(cfg, declared, perTenant).List(context.Background())
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("perTenant=%v: List = %v, want %q", perTenant, err, want)
		}
	}
}

func TestAnEmailMayOnlyPublishTheMergeTagsItDeclares(t *testing.T) {
	check := emailCheck(func() *proxy.RouteManifest {
		return &proxy.RouteManifest{Emails: proxy.Emails{"bookings": {"confirmed": {Model: "Booking", Details: map[string]string{"name": "name"}}}}}
	})
	if err := check("confirmed", []byte(`{"subject":"Hi {{name}}","settings":{},"blocks":[]}`)); err != nil {
		t.Errorf("a declared detail: %v", err)
	}
	if err := check("confirmed", []byte(`{"subject":"Hi {{secret}}","settings":{},"blocks":[]}`)); err == nil {
		t.Error("a detail that is not declared was let through")
	}
}

// A preview and local work can hold copies of real people's records, so mail is off unless turned on.
func TestEmailsGoOutOnlyWhereTheServerWasToldTo(t *testing.T) {
	for _, c := range []struct {
		mode  string
		on    bool
		sends bool
	}{{"", false, false}, {"", true, true}, {"dev", true, false}} {
		cfg := &conf.GlobalConfiguration{Mode: c.mode}
		cfg.Mailer.RecordEmails = c.on
		account := emailAccount(cfg)
		if (account.Sender != nil) != c.sends || (account.Off == "") != c.sends {
			t.Errorf("mode %q, on %v: account = %+v, want sends = %v", c.mode, c.on, account, c.sends)
		}
	}
}

func TestAPictureInAnEmailHasAnAddressAnyoneCanOpen(t *testing.T) {
	if got, ok := pictureURL("https://api.example.test/")("site images", "/a b/c?.png"); !ok || got != "https://api.example.test/storage/v1/object/public/site%20images/a%20b/c%3F.png" {
		t.Errorf("address = %q, %v", got, ok)
	}
	if got, ok := pictureURL("")("images", "a.png"); ok {
		t.Errorf("with no public address: %q, want none", got)
	}
}

// With a database address it cannot read, the server still starts, and its queue sends nothing.
func TestTheEmailQueueStopsAtOnceWhenTheDatabaseAddressCannotBeRead(t *testing.T) {
	cfg := &config.Config{DatabaseURL: "postgres://[::1"}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		newEmailOutbox(cfg, nil, newEmailsService(cfg, nil, false), false, "").Run(context.Background())
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the queue is running with no way to elect a sender")
	}
}

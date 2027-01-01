package emaildesigns

import (
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// A database that stops answering is a plain 500, with nothing of the database in it.
func TestADatabaseThatStopsAnsweringIsAnError(t *testing.T) {
	manifest := &live{}
	manifest.declare("confirmed")
	svc := running(t, emailDB(t), manifest)
	eventually(t, "the store", func() bool { return listStatus(svc) == http.StatusOK })
	svc.opened().Close()
	body := `{"baseVersion":0,"design":` + string(design("one")) + `}`
	for _, c := range []struct{ method, target, body string }{
		{"GET", "/designs", ""},
		{"GET", "/designs/confirmed", ""},
		{"PUT", "/designs/confirmed/draft", body},
		{"POST", "/designs/confirmed/publish", ""},
		{"GET", "/designs/confirmed/versions", ""},
		{"GET", "/designs/confirmed/versions/1", ""},
		{"POST", "/designs/confirmed/versions/1/restore", ""},
	} {
		code, got := call(svc, c.method, c.target, c.body)
		if code != http.StatusInternalServerError || !strings.Contains(got, "could not read or change the email design") || strings.Contains(got, "pool") {
			t.Errorf("%s %s = %d %s", c.method, c.target, code, got)
		}
	}
	if _, err := svc.Live(ctx, "confirmed"); err == nil {
		t.Error("Live answered from a closed database")
	}
}

func TestEveryRouteSaysEmailsAreOff(t *testing.T) {
	svc := New(Deps{})
	for _, c := range []struct{ method, target string }{
		{"GET", "/designs"}, {"GET", "/designs/x"}, {"PUT", "/designs/x/draft"}, {"POST", "/designs/x/publish"},
		{"GET", "/designs/x/versions"}, {"GET", "/designs/x/versions/1"}, {"POST", "/designs/x/versions/1/restore"},
	} {
		if code, got := call(svc, c.method, c.target, ""); code != http.StatusServiceUnavailable || !strings.Contains(got, "emails are off") {
			t.Errorf("%s %s = %d %s", c.method, c.target, code, got)
		}
	}
}

func TestADatabaseThatCannotBeUsedIsNamed(t *testing.T) {
	manifest := &live{}
	manifest.declare("confirmed")
	svc := running(t, "postgres://nobody:x@127.0.0.1:1/none?connect_timeout=1", manifest)
	eventually(t, "the reason", func() bool {
		code, body := call(svc, "GET", "/designs", "")
		return code == http.StatusServiceUnavailable && strings.Contains(body, "server log says why")
	})
}

// The login may reach the schema but not make tables in it: the engine's grant is not there yet.
func TestASchemaWithoutTheGrantCannotBeUsedYet(t *testing.T) {
	dsn := emailDB(t)
	login, dsnFor := grantedLogin(t, dsn)
	if _, err := OpenStore(ctx, dsnFor, Rules{}); err == nil {
		t.Fatal("the store opened without the grant")
	}
	execOn(t, dsn, "grant usage, create on schema email to "+login)
	st, err := OpenStore(ctx, dsnFor, Rules{})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
}

func TestNoManifestMeansNoEmails(t *testing.T) {
	if m := New(Deps{Manifest: func() *proxy.RouteManifest { return nil }}).manifest(); m == nil || len(m.Emails) != 0 {
		t.Errorf("manifest = %+v", m)
	}
}

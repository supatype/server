package gateway

import (
	"net/http"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// compositeManifest is publishManifest plus Doc, a one-field drafts model, and Seat, a versioned drafts model keyed on org and seat.
func compositeManifest() *proxy.RouteManifest {
	m := publishManifest()
	fields := []proxy.AppMCPField{
		{Name: "org", Type: "text", Readable: true},
		{Name: "seat", Type: "integer", Readable: true},
		{Name: "title", Type: "text", Readable: true, Writable: true},
	}
	m.MCPApp.Models = append(m.MCPApp.Models,
		proxy.AppMCPModel{Model: "Doc", Schema: "public", Table: "doc", Operations: []string{"read", "create", "update"}, Key: []string{"id"}, Fields: fields, Drafts: true},
		proxy.AppMCPModel{Model: "Seat", Schema: "public", Table: "seat", Operations: []string{"read", "create", "update", "publish"}, Key: []string{"org", "seat"}, Fields: fields, Versions: true, Drafts: true},
	)
	return m
}

func TestAppMCPACompositeModelIsNamedByRecordKey(t *testing.T) {
	cases := map[string]restCall{
		"publish":            publishCall(`{"model_table":"seat","record_key":{"org":"acme","seat":3}}`),
		"publish with extra": publishCall(`{"model_table":"seat","record_key":{"org":"acme","seat":"3"},"version":2,"locales":["en"]}`),
		"create_draft":       createDraftCall(`{"model_table":"seat","record_key":{"org":"acme","seat":3},"data":{"title":"x"}}`),
		"a one-field model":  publishCall(`{"model_table":"post","record_id":"p1"}`),
	}
	for name, c := range cases {
		a := newAppRig(t, compositeManifest())
		code, _, got := c.send(t, a, c.token(t))
		if _, ok := a.lastHit(); code != http.StatusOK || !ok {
			t.Errorf("%s: status %d %v, reached the data API %v", name, code, got, ok)
		}
	}
}

func TestAppMCPRefusesARecordNamedTheWrongWay(t *testing.T) {
	cases := map[string]restCall{
		"record_id on a composite model":        publishCall(`{"model_table":"seat","record_id":"acme"}`),
		"both on a composite model":             publishCall(`{"model_table":"seat","record_id":"acme","record_key":{"org":"acme","seat":3}}`),
		"neither on a composite model":          publishCall(`{"model_table":"seat"}`),
		"a partial key":                         publishCall(`{"model_table":"seat","record_key":{"org":"acme"}}`),
		"an extra key part":                     publishCall(`{"model_table":"seat","record_key":{"org":"acme","seat":3,"foo":1}}`),
		"a key part under another name":         publishCall(`{"model_table":"seat","record_key":{"org":"acme","team":3}}`),
		"a boolean key part":                    publishCall(`{"model_table":"seat","record_key":{"org":"acme","seat":true}}`),
		"a null key part":                       publishCall(`{"model_table":"seat","record_key":{"org":"acme","seat":null}}`),
		"a record_key that is a string":         publishCall(`{"model_table":"seat","record_key":"acme"}`),
		"a record_key that is null":             publishCall(`{"model_table":"seat","record_key":null}`),
		"a record_key that is a list":           publishCall(`{"model_table":"seat","record_key":["acme",3]}`),
		"record_key on a one-field model":       publishCall(`{"model_table":"post","record_key":{"id":"p1"}}`),
		"both on a one-field model":             publishCall(`{"model_table":"post","record_id":"p1","record_key":{"id":"p1"}}`),
		"create_draft, record_id on composite":  createDraftCall(`{"model_table":"seat","record_id":"acme","data":{"title":"x"}}`),
		"create_draft, partial key":             createDraftCall(`{"model_table":"seat","record_key":{"org":"acme"},"data":{"title":"x"}}`),
		"create_draft, record_key on one-field": createDraftCall(`{"model_table":"doc","record_key":{"id":"d1"},"data":{"title":"x"}}`),
	}
	for name, c := range cases {
		a := newAppRig(t, compositeManifest())
		code, _, got := c.send(t, a, c.token(t))
		if code != http.StatusBadRequest {
			t.Errorf("%s: status %d %v, want the generic 400", name, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", name)
		}
	}
}

func TestAppMCPCreateRecordTakesNoRecordKey(t *testing.T) {
	c := createRecordCall(`{"model_table":"seat","record_key":{"org":"acme","seat":3},"data":{"title":"x"}}`)
	a := newAppRig(t, compositeManifest())
	code, _, got := c.send(t, a, c.token(t))
	if code != http.StatusBadRequest {
		t.Errorf("status %d %v, want 400: create_record has no record_key argument", code, got)
	}
	if _, ok := a.lastHit(); ok {
		t.Error("reached the data API")
	}
}

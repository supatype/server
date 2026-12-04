package gateway

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// draftsManifest is appManifest plus the models a drafts write is judged against: Doc keeps drafts
// and offers create and update, Slip keeps drafts but offers neither, Plain offers both and has no
// drafts, and Locked has a read-only owner column.
func draftsManifest() *proxy.RouteManifest {
	m := appManifest()
	fields := []proxy.AppMCPField{
		{Name: "id", Type: "uuid", Readable: true},
		{Name: "title", Type: "text", Readable: true, Writable: true},
		{Name: "owner", Type: "uuid", Readable: true},
	}
	m.MCPApp.Models = append(m.MCPApp.Models,
		proxy.AppMCPModel{Model: "Doc", Schema: "public", Table: "doc", Operations: []string{"read", "create", "update"}, Key: []string{"id"}, Fields: fields, Drafts: true},
		proxy.AppMCPModel{Model: "Slip", Schema: "public", Table: "slip", Operations: []string{"read"}, Key: []string{"id"}, Fields: fields, Drafts: true},
		proxy.AppMCPModel{Model: "Plain", Schema: "public", Table: "plain", Operations: []string{"read", "create", "update"}, Key: []string{"id"}, Fields: fields},
	)
	return m
}

func draftCall(path, body string) restCall {
	return restCall{
		method: http.MethodPost, target: path, body: body,
		header: map[string]string{"Content-Profile": "supatype"},
	}
}

func createRecordCall(body string) restCall { return draftCall(createRecordPath, body) }
func createDraftCall(body string) restCall  { return draftCall(createDraftPath, body) }

func TestAppMCPDraftWritesAreAdmittedForAModelThatKeepsDrafts(t *testing.T) {
	cases := map[string]restCall{
		"create_record": createRecordCall(`{"model_table":"doc","data":{"title":"x"}}`),
		"create_draft":  createDraftCall(`{"model_table":"doc","record_id":"d1","data":{"title":"x"}}`),
	}
	for name, c := range cases {
		a := newAppRig(t, draftsManifest())
		code, _, got := c.send(t, a, c.token(t))
		hit, ok := a.lastHit()
		if code != http.StatusOK || !ok || hit.upstream != "postgrest" || hit.path != "/rpc/"+name {
			t.Errorf("%s: status %d %v, reached %v %s", name, code, got, ok, hit.path)
			continue
		}
		if hit.header.Get("Content-Profile") != "supatype" {
			t.Errorf("%s: Content-Profile %q", name, hit.header.Get("Content-Profile"))
		}
		if hit.header.Get("Content-Length") != strconv.Itoa(len(c.body)) {
			t.Errorf("%s: Content-Length %q, want the body the check read to be sent on", name, hit.header.Get("Content-Length"))
		}
	}
}

func TestAppMCPDraftWritesAreRefusedWhenTheModelDoesNotOfferThem(t *testing.T) {
	cases := map[string]struct {
		call   restCall
		mutate func(*proxy.RouteManifest)
	}{
		"create_record on an unexposed model":     {createRecordCall(`{"model_table":"secret","data":{"title":"x"}}`), nil},
		"create_draft on an unexposed model":      {createDraftCall(`{"model_table":"secret","record_id":"d1","data":{"title":"x"}}`), nil},
		"create_record on a model with no drafts": {createRecordCall(`{"model_table":"plain","data":{"title":"x"}}`), nil},
		"create_draft on a model with no drafts":  {createDraftCall(`{"model_table":"plain","record_id":"d1","data":{"title":"x"}}`), nil},
		"create_record without create":            {createRecordCall(`{"model_table":"slip","data":{"title":"x"}}`), nil},
		"create_draft without update":             {createDraftCall(`{"model_table":"slip","record_id":"d1","data":{"title":"x"}}`), nil},
		"create_record with create off at runtime": {createRecordCall(`{"model_table":"doc","data":{"title":"x"}}`), func(m *proxy.RouteManifest) {
			m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{"Doc": {Operations: []string{"create"}}}
		}},
		"create_draft with update off at runtime": {createDraftCall(`{"model_table":"doc","record_id":"d1","data":{"title":"x"}}`), func(m *proxy.RouteManifest) {
			m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{"Doc": {Operations: []string{"update"}}}
		}},
		"the project switched off at runtime": {createRecordCall(`{"model_table":"doc","data":{"title":"x"}}`), func(m *proxy.RouteManifest) {
			m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{"*": {All: true}}
		}},
	}
	for name, c := range cases {
		m := draftsManifest()
		if c.mutate != nil {
			c.mutate(m)
		}
		a := newAppRig(t, m)
		code, _, got := c.call.send(t, a, c.call.token(t))
		if code != http.StatusForbidden || got["error"] != "not_exposed" {
			t.Errorf("%s: status %d %v, want 403 not_exposed", name, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", name)
		}
	}
}

func TestAppMCPDraftWritesNeedTheWriteScope(t *testing.T) {
	for _, c := range []restCall{
		createRecordCall(`{"model_table":"doc","data":{"title":"x"}}`),
		createDraftCall(`{"model_table":"doc","record_id":"d1","data":{"title":"x"}}`),
	} {
		a := newAppRig(t, draftsManifest())
		c.scope = "mcp:read"
		code, _, got := c.send(t, a, c.token(t))
		if code != http.StatusForbidden || got["error"] != "insufficient_scope" {
			t.Errorf("%s: status %d %v, want 403 insufficient_scope", c.target, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", c.target)
		}
	}
}

func TestAppMCPDraftWritesRefuseAColumnThatIsNotWritable(t *testing.T) {
	for _, c := range []restCall{
		createRecordCall(`{"model_table":"doc","data":{"title":"x","owner":"u1"}}`),
		createRecordCall(`{"model_table":"doc","data":{"nope":"x"}}`),
		createDraftCall(`{"model_table":"doc","record_id":"d1","data":{"id":"d2"}}`),
		createDraftCall(`{"model_table":"doc","record_id":"d1","data":{"title":"x","nope":1}}`),
	} {
		a := newAppRig(t, draftsManifest())
		code, _, got := c.send(t, a, c.token(t))
		if code != http.StatusBadRequest || got["error"] != "not_exposed" {
			t.Errorf("%s %s: status %d %v, want 400 not_exposed", c.target, c.body, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s %s: reached the data API", c.target, c.body)
		}
	}
}

func TestAppMCPDraftWritesRefuseAnythingBeyondTheirArguments(t *testing.T) {
	cases := map[string]restCall{
		"create_record with a record_id":   createRecordCall(`{"model_table":"doc","record_id":"d1","data":{"title":"x"}}`),
		"create_record with no data":       createRecordCall(`{"model_table":"doc"}`),
		"create_record with data a list":   createRecordCall(`{"model_table":"doc","data":[{"title":"x"}]}`),
		"create_record with null data":     createRecordCall(`{"model_table":"doc","data":null}`),
		"create_record with an extra key":  createRecordCall(`{"model_table":"doc","data":{"title":"x"},"extra":1}`),
		"create_record with no table":      createRecordCall(`{"data":{"title":"x"}}`),
		"create_record, table not text":    createRecordCall(`{"model_table":5,"data":{"title":"x"}}`),
		"create_record, body not JSON":     createRecordCall(`model_table=doc`),
		"create_record, empty body":        createRecordCall(``),
		"create_draft with no record_id":   createDraftCall(`{"model_table":"doc","data":{"title":"x"}}`),
		"create_draft, empty record_id":    createDraftCall(`{"model_table":"doc","record_id":"","data":{"title":"x"}}`),
		"create_draft, record_id a number": createDraftCall(`{"model_table":"doc","record_id":7,"data":{"title":"x"}}`),
		"create_draft with no data":        createDraftCall(`{"model_table":"doc","record_id":"d1"}`),
		"create_draft with an extra key":   createDraftCall(`{"model_table":"doc","record_id":"d1","data":{"title":"x"},"version":1}`),
		"a query string":                   createRecordCall(`{"model_table":"doc","data":{"title":"x"}}`).with(func(c *restCall) { c.target += "?select=id" }),
		"a plan request": createRecordCall(`{"model_table":"doc","data":{"title":"x"}}`).with(func(c *restCall) {
			c.header["Accept"] = "application/vnd.pgrst.plan+json"
		}),
	}
	for name, call := range cases {
		a := newAppRig(t, draftsManifest())
		code, _, got := call.send(t, a, call.token(t))
		if code != http.StatusBadRequest {
			t.Errorf("%s: status %d %v, want 400", name, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", name)
		}
	}
}

func TestAppMCPDraftWritesNeedPostAndTheSupatypeProfile(t *testing.T) {
	body := `{"model_table":"doc","data":{"title":"x"}}`
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		a := newAppRig(t, draftsManifest())
		c := createRecordCall(body)
		c.method = method
		code, _, got := c.send(t, a, c.token(t))
		if code != http.StatusForbidden || got["error"] != "not_exposed" {
			t.Errorf("%s: status %d %v, want 403 not_exposed", method, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", method)
		}
	}
	for name, profile := range map[string]string{"none": "", "public": "public", "different case": "Supatype"} {
		a := newAppRig(t, draftsManifest())
		c := createRecordCall(body)
		c.header = map[string]string{}
		if profile != "" {
			c.header["Content-Profile"] = profile
		}
		code, _, got := c.send(t, a, c.token(t))
		if code != http.StatusBadRequest || got["error"] != "not_exposed" {
			t.Errorf("%s: status %d %v, want 400 not_exposed", name, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", name)
		}
	}
}

func TestAppMCPDraftPathsRefuseEscapesAndNeighbours(t *testing.T) {
	body := `{"model_table":"doc","data":{"title":"x"}}`
	for _, target := range []string{
		"/rest/v1/rpc/create_recor%64", "/rest/v1/rpc/create_record/", "/rest/v1/rpc/Create_Record",
		"/rest/v1/rpc/create_record/extra", "/rest/v1/rpc/create_drafts",
	} {
		a := newAppRig(t, draftsManifest())
		c := createRecordCall(body)
		c.target = target
		code, _, got := c.send(t, a, c.token(t))
		if code != http.StatusForbidden || got["error"] != "not_exposed" {
			t.Errorf("%s: status %d %v, want 403 not_exposed", target, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", target)
		}
	}
}

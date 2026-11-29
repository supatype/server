package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
)

// pushedModels is a /studio/models answer: the manifest's models map as pushed.
const pushedModels = `{
  "Post": {"label": "Article", "versions": true, "drafts": true, "table": "posts", "primaryKey": "slug", "fields": [
    {"name": "id", "type": "uuid", "required": true},
    {"name": "title", "type": "text", "required": true},
    {"name": "note", "type": "text"}
  ]},
  "Author": {"fields": [{"name": "id", "type": "uuid", "required": true}]}
}`

func testCaller(tenant Tenant) Caller {
	return Caller{Identity: Identity{
		Project: projectOf(tenant), Sub: "u1", Token: testToken, TenantHeaders: kongHeaders(tenant),
	}}
}

// modelsUpstream answers /studio/models with body and status.
func modelsUpstream(status int, body string) *fakeUpstream {
	return (&fakeUpstream{}).reply(status, body)
}

func TestGatewaySchemaSourceAsksTheCallersGateway(t *testing.T) {
	up := modelsUpstream(http.StatusOK, pushedModels)
	if _, err := (GatewaySchemaSource{Upstream: up}).Models(context.Background(), testCaller(testTenant)); err != nil {
		t.Fatal(err)
	}
	got := up.only(t)
	if got.Method != http.MethodGet || got.Path != "/studio/models" || got.ActingMode != "" {
		t.Errorf("request = %s %s mode %q", got.Method, got.Path, got.ActingMode)
	}
	if got.Gateway != projectOf(testTenant).Gateway || got.Token != testToken {
		t.Errorf("gateway %q token %q: must be the caller's project and token", got.Gateway, got.Token)
	}
	if got.TenantHeaders.Get("X-Supatype-Tenant-Sig") != kongSig(testTenant) {
		t.Errorf("tenant headers = %v", got.TenantHeaders)
	}
}

func TestGatewaySchemaSourceListsModelsByName(t *testing.T) {
	src := GatewaySchemaSource{Upstream: modelsUpstream(http.StatusOK, pushedModels)}
	got, err := src.Models(context.Background(), testCaller(testTenant))
	if err != nil {
		t.Fatal(err)
	}
	want := []ModelSummary{{Name: "Author"}, {Name: "Post", Label: "Article", Versions: true, Drafts: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("models = %+v, want %+v", got, want)
	}
}

func TestGatewaySchemaSourceDescribesAModel(t *testing.T) {
	up := modelsUpstream(http.StatusOK, pushedModels).reply(http.StatusOK, pushedModels)
	src := GatewaySchemaSource{Upstream: up}
	got, err := src.Model(context.Background(), testCaller(testTenant), "Post")
	if err != nil {
		t.Fatal(err)
	}
	want := ModelDetail{
		ModelSummary: ModelSummary{Name: "Post", Label: "Article", Versions: true, Drafts: true},
		Table:        "posts",
		PrimaryKey:   "slug",
		Fields: []FieldSummary{
			{Name: "id", Type: "uuid", Required: true},
			{Name: "title", Type: "text", Required: true},
			{Name: "note", Type: "text"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("model = %+v, want %+v", got, want)
	}
	if _, err := src.Model(context.Background(), testCaller(testTenant), "Missing"); !errors.Is(err, ErrModelNotFound) {
		t.Errorf("missing model err = %v, want ErrModelNotFound", err)
	}
}

// A model the summary gives no table or key for is read from its own name and "id".
func TestGatewaySchemaSourceFallsBackForTableAndKey(t *testing.T) {
	src := GatewaySchemaSource{Upstream: modelsUpstream(http.StatusOK, pushedModels)}
	got, err := src.Model(context.Background(), testCaller(testTenant), "Author")
	if err != nil {
		t.Fatal(err)
	}
	if got.Table != "Author" || got.PrimaryKey != "id" || got.Drafts {
		t.Errorf("Author = %+v", got)
	}
	static, err := StaticSchemaSource{{ModelSummary: ModelSummary{Name: "post"}}}.Model(context.Background(), Caller{}, "post")
	if err != nil || static.Table != "post" || static.PrimaryKey != "id" {
		t.Errorf("static source = %+v, %v", static, err)
	}
}

// A project that has pushed no models answers {}: no summary, not an error.
func TestGatewaySchemaSourceWithNoModelsIsEmpty(t *testing.T) {
	for _, body := range []string{`{}`, `null`} {
		src := GatewaySchemaSource{Upstream: modelsUpstream(http.StatusOK, body).reply(http.StatusOK, body)}
		got, err := src.Models(context.Background(), testCaller(testTenant))
		if err != nil || len(got) != 0 {
			t.Errorf("%s: models = %+v, err = %v", body, got, err)
		}
		if _, err := src.Model(context.Background(), testCaller(testTenant), "Post"); !errors.Is(err, ErrModelNotFound) {
			t.Errorf("%s: err = %v, want ErrModelNotFound", body, err)
		}
	}
}

func TestGatewaySchemaSourceReportsFailure(t *testing.T) {
	for name, up := range map[string]*fakeUpstream{
		"refused":    modelsUpstream(http.StatusForbidden, `{"error":"forbidden"}`),
		"not json":   modelsUpstream(http.StatusOK, `<html>`),
		"not object": modelsUpstream(http.StatusOK, `[1]`),
	} {
		if _, err := (GatewaySchemaSource{Upstream: up}).Models(context.Background(), testCaller(testTenant)); err == nil {
			t.Errorf("%s: a failed read was swallowed", name)
		}
	}
	if _, err := (GatewaySchemaSource{}).Models(context.Background(), testCaller(testTenant)); !errors.Is(err, errNoSchemaUpstream) {
		t.Errorf("a source with no upstream: err = %v", err)
	}
}

var _ SchemaSource = GatewaySchemaSource{}

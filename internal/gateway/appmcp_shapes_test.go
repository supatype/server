package gateway

import (
	"net/http"
	"os"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
)

const pageAdminConfig = `{"models":[{"tableName":"page","fields":[` +
	`{"name":"body","widget":"richtext","options":{"blockTypes":[{"name":"callout","fields":[]}]}}]}]}`

func pageManifest() *proxy.RouteManifest {
	return &proxy.RouteManifest{
		Schema:   "public",
		Services: proxy.SwitchesOf(map[string]bool{proxy.ServiceFunctions: true, proxy.ServiceRealtime: true}),
		MCPApp: &proxy.AppMCP{Enabled: true, Name: "Acme", Models: []proxy.AppMCPModel{{
			Model: "Page", Schema: "public", Table: "page", ToolPrefix: "page", Operations: []string{"read"}, Key: []string{"id"},
			Fields: []proxy.AppMCPField{{Name: "id", Type: "uuid", Readable: true}, {Name: "body", Type: "jsonb", Readable: true, Writable: true}},
		}}},
	}
}

func bodyKind(t *testing.T, adminConfigPath string) any {
	t.Helper()
	a := &appRig{sessions: &fakeSessions{}, keys: &fakeKeys{}}
	withPath := func(c *config.Config) { c.AdminConfigPath = adminConfigPath }
	a.rig = newRigWith(t, "dev", pageManifest(),
		[]DepsOption{WithAppMCP(a.keys, appIssuer), WithSessionCheck(a.sessions.check)}, withMCPKey, withPath)
	rec := a.do(http.MethodGet, "/app-mcp/models", proven(signApp(t, appClaims()), testMCPKey, ""))
	models, _ := bodyOf(rec.Body.Bytes())["models"].([]any)
	fields, _ := models[0].(map[string]any)["fields"].([]any)
	return fields[1].(map[string]any)["kind"]
}

// /app-mcp/models tells the MCP which fields hold rich text or blocks, from the admin config a push
// recorded, and says nothing of it when there is none.
func TestModelsAnswerCarriesFieldKindsFromTheAdminConfig(t *testing.T) {
	t.Chdir(t.TempDir()) // the admin config path must be relative to the working directory
	path := "admin-config.json"
	if err := os.WriteFile(path, []byte(pageAdminConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := bodyKind(t, path); got != "richText" {
		t.Errorf("kind with an admin config = %v, want richText", got)
	}
	if got := bodyKind(t, "missing.json"); got != nil {
		t.Errorf("kind with no admin config = %v, want none", got)
	}
}

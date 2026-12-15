package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/restcache"
	"github.com/supatype/server/internal/utilities"
)

// appMCPFor resolves this request's pushed app MCP section, before the runtime switch is laid over it.
// A function for the same reason as Deps.Declared: a multi-tenant pod resolves its manifest per request.
type appMCPFor func(*http.Request) *proxy.AppMCP

// mcpConfigResponse is what GET and PATCH /config/mcp answer.
type mcpConfigResponse struct {
	Enabled      bool                `json:"enabled"`
	Name         string              `json:"name"`
	Instructions string              `json:"instructions"`
	Models       []proxy.AppMCPModel `json:"models"`
	// Tools are the declared custom tools. Each is switched off by its name with the value "all".
	Tools []proxy.AppMCPToolView `json:"tools"`
	// ConsentURL is mcp.app.consentUrl, null when none is configured.
	ConsentURL *string `json:"consent_url"`
	// DynamicRegistration is the effective app MCP setting, true when the entry says nothing.
	DynamicRegistration bool `json:"dynamic_registration"`
	// Limits are the caps the project asks for, null when none are set.
	Limits             *proxy.AppMCPLimits          `json:"limits"`
	DisabledOperations map[string]proxy.DisabledOps `json:"disabled_operations"`
}

// mcpPatch is the PATCH body. A pointer so a missing or null field is told apart from `{}`.
type mcpPatch struct {
	DisabledOperations *map[string]json.RawMessage `json:"disabled_operations"`
}

func mcpConfigRoute(store apiconfig.MCPSwitchStore, appFor appMCPFor, tenantOf func(*http.Request) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPatch {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if store == nil {
			writeErr(w, http.StatusServiceUnavailable, "the app MCP switch has no storage configured on this server")
			return
		}
		tenant := tenantOf(r)
		var app *proxy.AppMCP
		if appFor != nil {
			app = appFor(r)
		}
		if r.Method == http.MethodPatch && !patchMCPConfig(w, r, store, tenant, app) {
			return
		}
		current, err := store.Get(r.Context(), tenant)
		if err != nil {
			writeMCPStoreErr(w, err)
			return
		}
		utilities.WriteJSON(w, http.StatusOK, mcpView(app, current))
	}
}

func writeMCPStoreErr(w http.ResponseWriter, err error) {
	if errors.Is(err, apiconfig.ErrUnavailable) {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeErr(w, http.StatusInternalServerError, err.Error())
}

// mcpView is what the schema declares and what is switched off of it. Entries for models or operations
// the schema no longer declares are left out, so what Studio shows is only what it can act on.
func mcpView(app *proxy.AppMCP, stored apiconfig.MCPSwitch) mcpConfigResponse {
	out := emptyMCPView()
	if app == nil {
		return out
	}
	fillMCPView(&out, app)
	visibleSwitch(out.DisabledOperations, stored, declaredOps(app), declaredTools(app))
	return out
}

func emptyMCPView() mcpConfigResponse {
	return mcpConfigResponse{
		Models: []proxy.AppMCPModel{}, Tools: []proxy.AppMCPToolView{},
		DynamicRegistration: true, DisabledOperations: map[string]proxy.DisabledOps{},
	}
}

func fillMCPView(out *mcpConfigResponse, app *proxy.AppMCP) {
	out.Enabled = app.Enabled
	out.Name = app.Name
	out.Instructions = app.Instructions
	out.DynamicRegistration = app.DynamicRegistrationEnabled()
	if app.Limits != nil {
		limits := *app.Limits
		out.Limits = &limits
	}
	out.Models = append(out.Models, cloneModels(app.Models)...)
	for _, t := range app.Tools {
		out.Tools = append(out.Tools, t.View())
	}
	if app.ConsentURL != "" {
		consent := app.ConsentURL
		out.ConsentURL = &consent
	}
}

func visibleSwitch(out map[string]proxy.DisabledOps, stored apiconfig.MCPSwitch, declared map[string][]string, tools map[string]bool) {
	for model, d := range stored {
		ops, ok := declared[model]
		switch {
		case tools[model] && d.All:
			out[model] = d
		case model == "*" || (ok && d.All):
			out[model] = d
		case ok:
			if kept := keepDeclared(d.Operations, ops); len(kept) > 0 {
				out[model] = proxy.DisabledOps{Operations: kept}
			}
		}
	}
}

func keepDeclared(ops, declared []string) []string {
	kept := []string{}
	for _, op := range ops {
		if slices.Contains(declared, op) {
			kept = append(kept, op)
		}
	}
	return kept
}

// patchMCPConfig validates and stores the replacement, answering the caller itself when it cannot.
func patchMCPConfig(w http.ResponseWriter, r *http.Request, store apiconfig.MCPSwitchStore, tenant string, app *proxy.AppMCP) bool {
	var body mcpPatch
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON: send {\"disabled_operations\": {...}}")
		return false
	}
	if body.DisabledOperations == nil {
		writeErr(w, http.StatusBadRequest, "disabled_operations is required: send {\"disabled_operations\": {}} to switch nothing off")
		return false
	}
	next, msg := validateMCPSwitch(*body.DisabledOperations, app)
	if msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return false
	}
	if err := store.Set(r.Context(), tenant, next); err != nil {
		writeMCPStoreErr(w, err)
		return false
	}
	return true
}

// validateMCPSwitch turns the request into a switch, or says why it cannot. Each entry is parsed here
// rather than by proxy.DisabledOps, which reads anything it does not recognise as "all": right for a
// manifest that must not fail to load, wrong for a request that should be told it is malformed.
func validateMCPSwitch(raw map[string]json.RawMessage, app *proxy.AppMCP) (apiconfig.MCPSwitch, string) {
	declared := declaredOps(app)
	models := sortedKeys(declared)
	tools := declaredTools(app)
	out := apiconfig.MCPSwitch{}
	for _, model := range sortedKeys(raw) {
		d, msg := parseDisabled(model, raw[model])
		if msg == "" {
			msg = checkDeclared(model, d, declared, models, tools)
		}
		if msg != "" {
			return nil, msg
		}
		if d.All || len(d.Operations) > 0 {
			out[model] = d
		}
	}
	return out, ""
}

// declaredOps is each exposed model's declared operations.
func declaredOps(app *proxy.AppMCP) map[string][]string {
	out := map[string][]string{}
	if app == nil {
		return out
	}
	for _, m := range app.Models {
		out[m.Model] = m.Operations
	}
	return out
}

// declaredTools is the names of the custom tools the schema declares.
func declaredTools(app *proxy.AppMCP) map[string]bool {
	out := map[string]bool{}
	if app == nil {
		return out
	}
	for _, t := range app.Tools {
		out[t.Name] = true
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// parseDisabled reads `"all"` or a list of operation names, nothing else.
func parseDisabled(model string, raw json.RawMessage) (proxy.DisabledOps, string) {
	shape := fmt.Sprintf("disabled_operations[%q] must be \"all\" or a list of operations, such as [\"delete\"]", model)
	var word string
	if json.Unmarshal(raw, &word) == nil {
		if word != "all" {
			return proxy.DisabledOps{}, shape + fmt.Sprintf("; %q is not recognised", word)
		}
		return proxy.DisabledOps{All: true}, ""
	}
	var ops []string
	if err := json.Unmarshal(raw, &ops); err != nil || ops == nil {
		return proxy.DisabledOps{}, shape
	}
	uniq := []string{}
	for _, op := range ops {
		if !slices.Contains(uniq, op) {
			uniq = append(uniq, op)
		}
	}
	return proxy.DisabledOps{Operations: uniq}, ""
}

// checkDeclared refuses a model the schema does not expose, and an operation that model does not
// declare. "*" is every model, so it may name any operation some model declares.
func checkDeclared(model string, d proxy.DisabledOps, declared map[string][]string, models []string, tools map[string]bool) string {
	allowed := allowedOps(model, declared)
	if _, isModel := declared[model]; tools[model] && !isModel {
		if !d.All {
			return fmt.Sprintf("tool %q can only be switched off as a whole: send \"all\", not a list of operations", model)
		}
		return ""
	}
	if model != "*" {
		if _, ok := declared[model]; !ok {
			return fmt.Sprintf("model %q is not exposed to the app MCP (exposed: %s). Give it an mcp block in the schema and push, or remove it from the request",
				model, listOrNone(models))
		}
	}
	for _, op := range d.Operations {
		if !slices.Contains(allowed, op) {
			return fmt.Sprintf("model %q does not declare operation %q (declared: %s). Add it to the model's mcp expose list and push, or remove it from the request",
				model, op, listOrNone(allowed))
		}
	}
	return ""
}

// allowedOps is what may be switched off for model: its declared operations, or for "*" every
// operation any model declares.
func allowedOps(model string, declared map[string][]string) []string {
	if model != "*" {
		return declared[model]
	}
	var all []string
	for _, ops := range declared {
		for _, op := range ops {
			if !slices.Contains(all, op) {
				all = append(all, op)
			}
		}
	}
	sort.Strings(all)
	return all
}

func listOrNone(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

// mcpTenant is the tenant a request's switch belongs to; see restcache.TenantRef.
func mcpTenant(cfg *config.Config) func(*http.Request) string {
	return func(r *http.Request) string {
		return restcache.TenantRef(r, cfg.ManagedProjectRef, cfg.VerifiesTenantHeader())
	}
}

// cloneModels copies the declared models so a response never aliases the manifest.
func cloneModels(models []proxy.AppMCPModel) []proxy.AppMCPModel {
	out := slices.Clone(models)
	for i := range out {
		out[i].Operations = slices.Clone(out[i].Operations)
		out[i].Key = slices.Clone(out[i].Key)
		out[i].Fields = slices.Clone(out[i].Fields)
	}
	return out
}

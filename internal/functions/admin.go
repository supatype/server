// Package functions provides the studio admin API for edge functions.
//
// Routes (all require the service-role Bearer token, in every mode):
//
//	GET    /list             list deployed functions (from the Lister: the workers calls go to)
//	GET    /{name}/logs      recent log lines for a function (?since=1h)
//	GET    /logs/tail        live log tail, relayed from the worker that runs ?function=name
//	GET    /env              list shared env var key names from .env.local
//	POST   /env              set a shared env var in .env.local
//	DELETE /env/{key}        remove a shared env var from .env.local
//	GET    /{name}/env       list function-specific env var key names
//	POST   /{name}/env       set a function-specific env var
//	DELETE /{name}/env/{key} remove a function-specific env var
//
// The gateway mounts the API whether or not the server has a functions directory. Without one the
// list is empty and the env routes, which read and write files in that directory, answer 409.
package functions

import (
	"bufio"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/deno"
	"github.com/supatype/server/internal/modes"
	"github.com/supatype/server/internal/utilities"
)

// LogSource is the part of the edge-function worker this API reads.
//
// Narrowed to the one method so the log endpoint can be exercised without
// supervising a real process, and so this package does not depend on the
// supervisor to serve a list of log lines.
type LogSource interface {
	// FunctionLogs is up to n of the newest lines `function` wrote since the given time, oldest first.
	FunctionLogs(function string, since time.Time, n int) []deno.LogLine
}

// Handler returns the functions admin API.
// manager may be nil when edge functions are disabled; the log route is then
// empty rather than absent.
func Handler(cfg *config.Config, functionsDir string, manager LogSource) http.Handler {
	return HandlerListing(cfg, functionsDir, manager, DirLister(functionsDir), nil)
}

// HandlerListing is Handler with the list taken from list rather than from functionsDir: the env
// routes still read and write functionsDir, but where functions run in workers the directory the
// server holds is not where they are.
// workers names the worker the live tail relays from, per request; nil means the one worker in
// cfg.FunctionsWorkerURL, if any.
func HandlerListing(cfg *config.Config, functionsDir string, manager LogSource, list Lister, workers WorkerResolver) http.Handler {
	return newRouter(cfg, functionsDir, manager, list, workers)
}

// routeTable is the admin API's routes over no directory, for asking whether a request is one of
// them. It is built by the same newRouter that serves the API, so the two cannot disagree.
var routeTable = newRouter(&config.Config{}, "", nil, DirLister(""), nil)

// IsAdminRoute reports whether method and path, below the mount that serves the admin API, name one
// of its routes. The gateway's old admin address dispatches on it, and the Studio proxy judges on
// it which requests there are administration rather than a call to a function named admin.
func IsAdminRoute(method, path string) bool {
	if path == "" {
		path = "/"
	}
	return routeTable.Match(chi.NewRouteContext(), method, path)
}

// ServesAdminAPI reports whether the admin API's old address, /functions/v1/admin, hands a request
// to the admin API rather than to the project's function named admin:
// the request carries the service role's key and names one of the API's routes (path is below the
// address). The gateway's dispatcher asks it of the request it holds, and the Studio proxy of the
// request it is about to forward, so the two agree on which one a request is.
func ServesAdminAPI(serviceRole bool, method, path string) bool {
	return serviceRole && IsAdminRoute(method, path)
}

// newRouter is the admin API: its routes, behind the service-role check.
func newRouter(cfg *config.Config, functionsDir string, manager LogSource, list Lister, workers WorkerResolver) chi.Router {
	if workers == nil {
		workers = staticWorker(cfg.FunctionsWorkerURL)
	}
	r := chi.NewRouter()

	r.Use(RequireServiceRoleMiddleware(cfg))

	r.Get("/list", listFunctions(list))
	r.Get("/{name}/logs", functionLogs(manager))
	// The live tail, relayed from the external worker. `FunctionLogs` above only answers when this
	// server supervises Deno itself, which it does not in Compose or on cloud: the read API was
	// there and nothing wrote to it.
	r.Get("/logs/tail", tailFunctionLogs(workers, cfg.WorkerSecret))
	addEnvRoutes(r, functionsDir)

	return r
}

// envRoute is one env route: its method and pattern, whether it reads the shared file or a
// function's, and what it does with that file.
type envRoute struct {
	method, pattern string
	shared          bool
	handler         func(envFile) http.HandlerFunc
}

// envRoutes are the env routes, stated once so the API serves the same ones with a functions
// directory and without one, as IsAdminRoute judges by.
var envRoutes = []envRoute{
	{http.MethodGet, "/env", true, listEnv},
	{http.MethodPost, "/env", true, setEnv},
	{http.MethodDelete, "/env/{key}", true, deleteEnv},
	{http.MethodGet, "/{name}/env", false, listEnv},
	{http.MethodPost, "/{name}/env", false, setEnv},
	{http.MethodDelete, "/{name}/env/{key}", false, deleteEnv},
}

// addEnvRoutes adds the env routes over functionsDir's files, or, with no directory, routes that
// refuse: the files would otherwise be read and written relative to the server's working directory.
func addEnvRoutes(r chi.Router, functionsDir string) {
	for _, route := range envRoutes {
		var handler http.Handler = http.HandlerFunc(noFunctionsDir)
		if functionsDir != "" {
			file := functionEnvFile(functionsDir)
			if route.shared {
				file = sharedEnvFile(functionsDir)
			}
			handler = route.handler(file)
		}
		r.Method(route.method, route.pattern, handler)
	}
}

// noFunctionsDir answers a route that needs the functions directory on a server with none.
func noFunctionsDir(w http.ResponseWriter, _ *http.Request) {
	utilities.WriteJSON(w, http.StatusConflict, map[string]string{
		"error": "no functions directory is configured on this server (SUPATYPE_DENO_FUNCTIONS_DIR)",
	})
}

// ─── Auth middleware ──────────────────────────────────────────────────────────

// RequireServiceRoleMiddleware rejects requests that don't carry the service-role key.
func RequireServiceRoleMiddleware(cfg *config.Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler { return requireServiceRole(cfg, next) }
}

// requireServiceRole rejects requests that don't carry the service-role key.
//
// The key comes from configuration rather than being read per request. That
// read was justified as supporting rotation without a restart, but nothing
// rotates it in place: the deployment sets it in the environment and a change
// replaces the pod. Reading it once keeps the whole surface in one place.
//
// Dev mode is not exempt. It used to be, and two surfaces sit behind this
// check: function administration and the control plane at `/platform/v1`,
// where the gateway presents the control plane secret on every request it
// forwards. A keyless dev path therefore let any edge function deployed to a
// dev stack reach both through the gateway. Every legitimate dev caller already
// holds the key: the CLI reads it from the project's `.env`, and Studio's dev
// bypass injects it when it elevates.
func requireServiceRole(cfg *config.Config, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(cfg.ServiceRoleKey) == "" {
			utilities.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "service role key not configured"})
			return
		}
		if !modes.ServiceRoleBearer(r, cfg.ServiceRoleKey) {
			utilities.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "service role key required"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ─── List functions ───────────────────────────────────────────────────────────

type functionMeta struct {
	Name        string `json:"name"`
	DeployedAt  string `json:"deployedAt,omitempty"`
	Invocations int    `json:"invocations24h"`
	AvgDuration int    `json:"avgDurationMs"`
}

// FunctionMeta is one function in the list, in the shape Studio reads.
type FunctionMeta = functionMeta

// Lister is where the list of functions comes from. The gateway supplies one that asks the workers
// calls are sent to; DirLister reads a directory.
type Lister func(*http.Request) ([]FunctionMeta, error)

// ErrWorkerUnavailable marks a list that could not be had because a functions worker could not be
// reached or answered badly. The API answers it 502, never an empty list: an empty list reads as
// "no functions deployed", which is false.
var ErrWorkerUnavailable = errors.New("functions worker unavailable")

// DirLister lists the functions in dir. No directory, or one that does not exist, lists none, as
// Studio reads an empty list as "no functions" where a 404 read as a failure.
func DirLister(dir string) Lister {
	return func(*http.Request) ([]FunctionMeta, error) { return ScanDir(dir) }
}

// ScanDir is the functions in dir, by the rules the worker discovers routes by.
func ScanDir(dir string) ([]FunctionMeta, error) {
	funcs := make([]FunctionMeta, 0)
	if dir == "" {
		return funcs, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return funcs, nil
		}
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		// The same rules the worker discovers routes by, because a name listed here that the
		// worker will not serve is a function somebody can select and invoke and only then be
		// told does not exist. `deno.d.ts`, the ambient types the CLI writes beside the
		// functions, was listed as a function called "deno.d" for exactly that reason.
		//
		// An underscore prefix is the convention for code that is shared rather than served:
		// `_shared/` holds helpers, and the worker reserves the prefix for its own routes.
		if strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") {
			continue
		}
		if e.IsDir() {
			// A directory is a function when it has an entrypoint, and something else when it
			// does not.
			if _, err := os.Stat(filepath.Join(dir, name, "index.ts")); err != nil {
				continue
			}
		} else {
			// `.d.ts` declares types for an editor and defines no handler at all.
			if !strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".d.ts") {
				continue
			}
			name = strings.TrimSuffix(name, ".ts")
		}

		meta := FunctionMeta{Name: name}
		// Use file mod time as a proxy for deployed-at.
		if info, err := e.Info(); err == nil {
			meta.DeployedAt = info.ModTime().UTC().Format(time.RFC3339)
		}
		funcs = append(funcs, meta)
	}
	return funcs, nil
}

func listFunctions(list Lister) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		funcs, err := list(r)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, ErrWorkerUnavailable) {
				status = http.StatusBadGateway
			}
			utilities.WriteJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		utilities.WriteJSON(w, http.StatusOK, map[string]any{"data": funcs})
	}
}

// ─── Function logs ────────────────────────────────────────────────────────────

type logEntry struct {
	Timestamp string `json:"timestamp"`
	Level     string `json:"level"`
	Message   string `json:"message"`
}

// functionLogs serves GET /{name}/logs: that function's newest 500 lines, oldest first. Lines that
// name no function, such as Deno's own compile errors, are not any one function's and are left out.
func functionLogs(manager LogSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if manager == nil {
			utilities.WriteJSON(w, http.StatusOK, map[string]any{"data": []logEntry{}})
			return
		}

		since := parseSince(r.URL.Query().Get("since"))
		raw := manager.FunctionLogs(chi.URLParam(r, "name"), since, 500)

		entries := make([]logEntry, len(raw))
		for i, l := range raw {
			entries[i] = logEntry{
				Timestamp: l.Timestamp.UTC().Format(time.RFC3339Nano),
				Level:     l.Level,
				Message:   l.Message,
			}
		}
		utilities.WriteJSON(w, http.StatusOK, map[string]any{"data": entries})
	}
}

func parseSince(s string) time.Time {
	if s == "" {
		return time.Now().UTC().Add(-1 * time.Hour)
	}
	// Parse standard Go duration strings e.g. "1h", "15m", "6h", "24h"
	d, err := time.ParseDuration(s)
	if err != nil {
		return time.Now().UTC().Add(-1 * time.Hour)
	}
	return time.Now().UTC().Add(-d)
}

// ─── Env files ────────────────────────────────────────────────────────────────

// validFunctionName is what a function may be called.
//
// The name becomes part of a filename, so it is checked rather than cleaned. A
// chi path parameter cannot contain a separator, which is what makes the
// current routes safe, but that is a property of the router and not of this
// code, and a future route with a wildcard would silently remove it.
var validFunctionName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// validSecretName is what a function secret may be called, one rule on every layer (decision D-65):
// letters, digits and underscore, not starting with a digit. Only setting is held to it, so a key
// that already has another name can still be removed.
var validSecretName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// secretNameProblem says why name is not a secret name, in the words the CLI and the cloud control
// plane use, or is empty when it is one.
func secretNameProblem(name string) string {
	if validSecretName.MatchString(name) {
		return ""
	}
	return `"` + name + `" is not a valid secret name: use letters, digits and underscore, and do not start with a digit.`
}

// envFile resolves which env file a request is about.
//
// The three operations (list, set and remove) are the same whether the file is
// the shared one or one function's; only which file differs. They were written
// out twice each, six handlers for three behaviours, and the copies had already
// drifted over which errors they checked.
type envFile func(*http.Request) (string, error)

// sharedEnvFile is .env.local, applying to every function.
func sharedEnvFile(dir string) envFile {
	return func(*http.Request) (string, error) {
		return filepath.Join(dir, ".env.local"), nil
	}
}

// functionEnvFile is .env.{name}.local, applying to one.
func functionEnvFile(dir string) envFile {
	return func(r *http.Request) (string, error) {
		name := strings.TrimSpace(chi.URLParam(r, "name"))
		if name == "" {
			return "", errors.New("function name required")
		}
		if !validFunctionName.MatchString(name) {
			return "", errors.New("function name must be letters, digits, hyphens or underscores")
		}
		return filepath.Join(dir, ".env."+name+".local"), nil
	}
}

// envRoot opens the directory an env file lives in, so both the read and the
// write are scoped to it. The file name carries a function name that arrived on
// a request, and the validation the route applies to it is the first line of
// defence rather than the only one.
func envRoot(path string) (*os.Root, string, error) {
	dir, name := filepath.Split(filepath.Clean(path))
	if dir == "" {
		dir = "."
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", err
	}
	return root, name, nil
}

func readEnvFile(path string) (map[string]string, error) {
	root, name, err := envRoot(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	defer func() {
		_ = root.Close()
	}()

	f, err := root.Open(name)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	defer func() {
		_ = f.Close()
	}()

	result := map[string]string{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		result[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return result, scanner.Err()
}

// secretValueProblem says why value cannot be written as one env line, or is
// empty when it can. Values are written raw as KEY=value, so a control
// character or newline could start another assignment, edge whitespace would
// be trimmed on read, and a leading quote or hash is read differently by dotenv
// parsers.
func secretValueProblem(value string) string {
	for _, r := range value {
		if unicode.IsControl(r) {
			return "value must not contain control characters or newlines"
		}
	}
	if strings.TrimSpace(value) != value {
		return "value must not start or end with whitespace"
	}
	if value != "" {
		switch value[0] {
		case '"', '\'':
			return "value must not start with a quote"
		case '#':
			return "value must not start with #"
		}
	}
	return ""
}

// writeEnvFile rewrites the file in key order, so setting one variable does not
// reshuffle the rest and turn every change into a whole-file diff.
func writeEnvFile(path string, vars map[string]string) error {
	var sb strings.Builder
	for _, k := range sortedKeys(vars) {
		if problem := secretValueProblem(vars[k]); problem != "" {
			return errors.New("env var " + k + ": " + problem)
		}
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(vars[k])
		sb.WriteByte('\n')
	}

	root, name, err := envRoot(path)
	if err != nil {
		return err
	}
	defer func() {
		_ = root.Close()
	}()

	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(sb.String())
	return errors.Join(writeErr, f.Close())
}

func sortedKeys(vars map[string]string) []string {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// load resolves the file for this request and reads it, answering the caller
// itself when either fails.
func load(w http.ResponseWriter, r *http.Request, file envFile) (path string, vars map[string]string, ok bool) {
	path, err := file(r)
	if err != nil {
		utilities.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return "", nil, false
	}
	vars, err = readEnvFile(path)
	if err != nil {
		utilities.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return "", nil, false
	}
	return path, vars, true
}

// listEnv answers with the key names. Values are never returned: the point of
// putting a secret in an env file is that reading it back is not an API.
func listEnv(file envFile) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, vars, ok := load(w, r, file)
		if !ok {
			return
		}
		utilities.WriteJSON(w, http.StatusOK, map[string]any{"data": sortedKeys(vars)})
	}
}

// save writes the file back and answers, so the two mutating endpoints report
// a failed write the same way rather than in two places that can drift.
func save(w http.ResponseWriter, path string, vars map[string]string, key, message string) {
	if err := writeEnvFile(path, vars); err != nil {
		utilities.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	utilities.WriteJSON(w, http.StatusOK, map[string]any{"data": map[string]string{"key": key, "message": message}})
}

func setEnv(file envFile) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Key == "" {
			utilities.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "key and value required"})
			return
		}
		if problem := secretNameProblem(body.Key); problem != "" {
			utilities.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": problem})
			return
		}
		if problem := secretValueProblem(body.Value); problem != "" {
			utilities.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": problem})
			return
		}

		path, vars, ok := load(w, r, file)
		if !ok {
			return
		}
		vars[body.Key] = body.Value
		save(w, path, vars, body.Key, "set")
	}
}

func deleteEnv(file envFile) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := chi.URLParam(r, "key")
		if key == "" {
			utilities.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "key required"})
			return
		}

		path, vars, ok := load(w, r, file)
		if !ok {
			return
		}
		if _, present := vars[key]; !present {
			utilities.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "key not found"})
			return
		}
		delete(vars, key)
		save(w, path, vars, key, "removed")
	}
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

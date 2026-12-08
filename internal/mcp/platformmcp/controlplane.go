package platformmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/mcpproof"
)

// proofTenant is the tenant field of every proof the platform MCP signs.
const proofTenant = "platform"

// SubjectHeader carries the verified subject on each control plane answer.
const SubjectHeader = "X-Supatype-MCP-Subject"

// maxAnswerBytes caps what is read of a control plane answer.
const maxAnswerBytes = 1 << 20

// defaultTimeout is how long a control plane call may take.
const defaultTimeout = 15 * time.Second

// idleConnsPerHost is how many idle connections to the control plane are kept. Every call goes to one
// host, so the default of 2 would reconnect under any concurrency.
const idleConnsPerHost = 32

// defaultClient is the client for control plane calls: a timeout, no redirects, and a pool sized for
// one busy host.
func defaultClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = idleConnsPerHost
	tr.MaxIdleConns = idleConnsPerHost
	return &http.Client{
		Transport:     tr,
		Timeout:       defaultTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ErrTokenRefused is a control plane answer of 401: the token is bad, or its session is dead. The
// client is answered with the MCP's 401 challenge so it signs in again.
var ErrTokenRefused = errors.New("the control plane refused the token")

// controlPlane calls the control plane's /internal/mcp/account routes as the caller.
type controlPlane struct {
	base  string
	key   string
	http  *http.Client
	clock func() time.Time
}

// answer is a control plane response that was not a transport failure.
type answer struct {
	status  int
	body    []byte
	subject string
}

// get calls the route with the caller's token as the bearer and a proof bound to it. Cookies are
// never sent: the request is built here and carries only these headers.
func (c controlPlane) get(ctx context.Context, token, target string) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+target, nil)
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	call := mcpproof.Call{Method: req.Method, Target: req.URL.RequestURI(), Tenant: proofTenant, Token: token}
	req.Header.Set(mcpproof.Header, mcpproof.Sign(c.key, call, c.clock()))
	resp, err := c.http.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close()
	body, err := mcpserver.ReadCapped(resp.Body, maxAnswerBytes)
	if err != nil {
		return answer{}, err
	}
	return answer{status: resp.StatusCode, body: body, subject: resp.Header.Get(SubjectHeader)}, nil
}

// refusalBody is the body of a 403, 404 or 409 answer.
type refusalBody struct {
	Error string   `json:"error"`
	Refs  []string `json:"refs"`
}

// refusal is an answer the agent can act on, as a tool error.
type refusal struct {
	message string
	// denied is a refusal of the person's request (not allowed, not found, ambiguous), as against a
	// fault in the service.
	denied bool
}

func (r refusal) Error() string { return r.message }

// refusalFor maps a non success answer to what the agent is told. A 401 is ErrTokenRefused instead.
func refusalFor(a answer) error {
	var b refusalBody
	_ = json.Unmarshal(a.body, &b)
	switch {
	case a.status == http.StatusUnauthorized:
		return ErrTokenRefused
	case a.status == http.StatusForbidden && b.Error == "invalid_proof":
		return refusal{message: "The platform MCP could not prove itself to the account service. This is a server fault you cannot fix: tell the user and try again later."}
	case a.status == http.StatusForbidden:
		return refusal{denied: true, message: "Not allowed: that is outside the organisations the user chose when they connected, or they have left the organisation. Ask the user to reconnect and choose the organisation."}
	case a.status == http.StatusNotFound:
		return refusal{denied: true, message: "Nothing matches that in the organisations the user chose. Call list_projects to see the refs and slugs."}
	case a.status == http.StatusConflict:
		return refusal{denied: true, message: "That slug matches more than one project. Call get_project again with one of these refs: " + strings.Join(b.Refs, ", ")}
	default:
		return refusal{message: fmt.Sprintf("The account service is unavailable (status %d). Try again shortly.", a.status)}
	}
}

// fetch calls the route and decodes {"data": ...} into out. It returns the verified subject.
func fetch[T any](ctx context.Context, c controlPlane, token, target string, out *T) (string, error) {
	a, err := c.get(ctx, token, target)
	if err != nil {
		return "", refusal{message: "The account service could not be reached. Try again shortly."}
	}
	if a.status != http.StatusOK {
		return a.subject, refusalFor(a)
	}
	var env struct {
		Data T `json:"data"`
	}
	if err := json.Unmarshal(a.body, &env); err != nil {
		return a.subject, refusal{message: "The account service gave an answer this server could not read. Try again shortly."}
	}
	*out = env.Data
	return a.subject, nil
}

// targetFor builds a route with an optional query, escaping every value.
func targetFor(path string, query url.Values) string {
	if len(query) == 0 {
		return path
	}
	return path + "?" + query.Encode()
}

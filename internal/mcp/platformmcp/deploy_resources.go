package platformmcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// deployResource is a document a tool group offers to read. The control plane holds it and judges who
// may read it, as it does for a tool call.
type deployResource struct {
	resource *sdk.Resource
	// path is the control plane route that answers it.
	path string
}

// registerDeployResources adds the groups' resources to the server a deploy token is given.
func registerDeployResources(s *sdk.Server, e tools) {
	for _, g := range e.groups {
		for _, r := range g.resources {
			s.AddResource(r.resource, e.resourceHandler(r))
		}
	}
}

// resourceHandler reads one resource as the caller, under the frame every call runs in.
func (e tools) resourceHandler(r deployResource) sdk.ResourceHandler {
	return func(ctx context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		var id identity
		ok := false
		if req != nil && req.Extra != nil {
			id, ok = identityOf(req.Extra.TokenInfo)
		}
		if !ok {
			return nil, errors.New("no verified identity on this call")
		}
		entry := mcpserver.AuditEntry{
			Sub: id.Sub, ClientID: id.ClientID, Tenant: proofTenant, Tool: r.resource.URI,
			Surface: mcpserver.SurfacePlatform, Result: mcpserver.ResultOK,
		}
		var text string
		var failure error
		// The guard answers a tool result for a call it turned away, which a resource read gives as an error.
		refused, _ := mcpserver.Guard(e.frame, id.Key, entry, func(entry *mcpserver.AuditEntry) (*sdk.CallToolResult, struct{}) {
			text, failure = e.readResource(ctx, id, r.path, entry)
			return nil, struct{}{}
		})
		if refused != nil {
			return nil, errors.New(textContentOf(refused))
		}
		if failure != nil {
			return nil, failure
		}
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: r.resource.URI, MIMEType: r.resource.MIMEType, Text: text}}}, nil
	}
}

// readResource gets the document and records how the read ended.
func (e tools) readResource(ctx context.Context, id identity, path string, entry *mcpserver.AuditEntry) (string, error) {
	a, err := e.sendDeploy(ctx, id, deployRequest{method: http.MethodGet, path: path}, nil)
	if err == nil && a.subject != "" {
		entry.Sub = a.subject
	}
	if err == nil && a.status == http.StatusUnauthorized {
		err = ErrTokenRefused
	}
	if err == nil && a.status >= http.StatusBadRequest {
		err = deployRefusal(a)
	}
	if err == nil {
		err = confirmSubject(id, a.subject)
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err == nil && (json.Unmarshal(a.body, &env) != nil || len(env.Data) == 0) {
		err = refusal{message: msgUnreadable}
	}
	if err != nil {
		recordFailure(id, entry, err)
		return "", err
	}
	return string(env.Data), nil
}

// textContentOf is the text of a tool result, to carry it where only an error can go.
func textContentOf(res *sdk.CallToolResult) string {
	text := ""
	for _, c := range res.Content {
		if t, ok := c.(*sdk.TextContent); ok {
			text += t.Text
		}
	}
	return text
}

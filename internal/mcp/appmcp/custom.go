package appmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"strings"
	"unicode"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// Custom tools (Phase-15.6 phase 3, spec 6.1): the project's own tools beside the generated ones. The
// gateway judges who may call one and runs it, so this file only describes the tool and passes the call on.

// OpCall is the operation of a custom tool in the audit line.
const OpCall = "call"

// confirmProperty is the confirm argument of a tool that asks the person first, worded as delete's.
var confirmProperty = schema{
	"type":        "boolean",
	"description": "true to confirm: deleting cannot be undone. Leave it out and a client that can ask the person will ask them",
}

// toolSpecs are the custom tools the caller's scopes allow, in manifest order. A read-only tool needs
// mcp:read and one that can write needs mcp:write, as the generated tools do.
func toolSpecs(ts toolSet, c mcpserver.Caller, mf Manifest) []toolSpec {
	var specs []toolSpec
	for _, t := range mf.Tools {
		if (t.ReadOnly && c.Perms.Read) || (!t.ReadOnly && c.Perms.Write) {
			specs = append(specs, customSpec(ts, c, t))
		}
	}
	return specs
}

// titleOfToolName is the title of a custom tool, made from its name the way the TypeScript derivation
// makes it: underscores and hyphens become spaces and the first letter is capitalised, so
// summarise_week is "Summarise week". A name of separators alone is its own title, so no tool is without one.
func titleOfToolName(name string) string {
	words := strings.FieldsFunc(name, func(r rune) bool { return r == '_' || r == '-' })
	title := strings.Join(words, " ")
	if title == "" {
		return name
	}
	first, size := utf8.DecodeRuneInString(title)
	return string(unicode.ToUpper(first)) + title[size:]
}

// customSpec is one custom tool. Its schema is the developer's, plus confirm when it asks first; its
// annotations follow read_only and destructive.
func customSpec(ts toolSet, c mcpserver.Caller, t Tool) toolSpec {
	return toolSpec{
		title: titleOfToolName(t.Name),
		name:  t.Name, description: t.Description, op: OpCall, schema: t.inputSchema(),
		hints: hints(t.ReadOnly, t.Destructive, false),
		run: func(ctx context.Context, a toolArgs) (any, error) {
			if t.Confirm {
				outcome, err := ts.confirm(ctx, c, t.Name, a, t.Description+". Run it?")
				if err != nil {
					return nil, err
				}
				if outcome == confirmDeclined {
					return declined("the call to " + t.Name), nil
				}
			}
			body, err := a.without(confirmField).encode()
			if err != nil {
				return nil, err
			}
			reply, err := ts.gw.tool(ctx, c, t.Name, body)
			if err != nil {
				return nil, err
			}
			return customAnswer{body: reply.body, cut: reply.cut, max: t.maxOutput()}, nil
		},
	}
}

func (t Tool) maxOutput() int {
	if t.MaxOutputBytes > 0 {
		return t.MaxOutputBytes
	}
	return maxOutputBytes
}

// inputSchema is the declared input with confirm added when the tool asks first. The developer's own
// schema is not written to.
func (t Tool) inputSchema() schema {
	out := maps.Clone(t.Input)
	if out == nil {
		out = objectSchema(schema{}, nil)
	}
	if !t.Confirm {
		return out
	}
	props, _ := out["properties"].(map[string]any)
	next := make(map[string]any, len(props)+1)
	maps.Copy(next, props)
	next[confirmField] = confirmProperty
	out["properties"] = next
	return out
}

// customAnswer is what a custom tool answered, before it is held to the tool's own cap.
type customAnswer struct {
	body []byte
	// cut is true when the gateway left rows off to fit the cap.
	cut bool
	max int
}

// result is the answer as the agent reads it. Within the cap, a JSON object is also the structured
// content and anything else is text only. Over it, the text is cut at a UTF-8 boundary, there is no
// structured content, and the text ends by saying where and why.
func (a customAnswer) result() *sdk.CallToolResult {
	body := bytes.TrimSpace(a.body)
	if a.cut || len(body) > a.max {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: cutText(body, a.max)}}}
	}
	res := &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(body)}}}
	if len(body) > 0 && body[0] == '{' && json.Valid(body) {
		res.StructuredContent = json.RawMessage(body)
	}
	return res
}

package mcpserver

import (
	"fmt"
	"reflect"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// shapes replaces the schema inferred for named properties. A json.RawMessage
// field is inferred as an array of bytes, which is not what it carries, so each
// one is given the schema of the JSON it really holds.
type shapes map[string]*jsonschema.Schema

func objectShape(description string) *jsonschema.Schema {
	return &jsonschema.Schema{Type: "object", Description: description}
}

func arrayShape(description string) *jsonschema.Schema {
	return &jsonschema.Schema{Type: "array", Description: description}
}

// anyShape accepts any JSON value.
func anyShape(description string) *jsonschema.Schema {
	return &jsonschema.Schema{Description: description}
}

// schemaOf infers the schema of T and then applies the property replacements.
// A type that cannot be described is a bug in this package, so it panics at
// registration, which every test that lists tools reaches.
func schemaOf[T any](replace shapes) *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(fmt.Sprintf("mcpserver: schema for %T: %v", *new(T), err))
	}
	for name, shape := range replace {
		if _, ok := s.Properties[name]; !ok {
			panic(fmt.Sprintf("mcpserver: schema for %T has no property %q", *new(T), name))
		}
		s.Properties[name] = shape
	}
	return s
}

// toolSchemaKey identifies one schema: the Go type it describes, which is also a tool's own, since
// each tool has its own input and output types.
type toolSchemaKey struct {
	tool string
	typ  reflect.Type
}

// toolSchemas holds the schema built for each tool and type, so the reflection runs once per process
// and not once per request: a stateless server is built for every call. The same pointer is what the
// SDK's schema cache keys its resolved copy on.
var toolSchemas sync.Map

// cachedSchemaOf is schemaOf, built once per tool and type. The schemas are never changed after
// they are built.
func cachedSchemaOf[T any](tool string, replace shapes) *jsonschema.Schema {
	key := toolSchemaKey{tool: tool, typ: reflect.TypeFor[T]()}
	if s, ok := toolSchemas.Load(key); ok {
		return s.(*jsonschema.Schema)
	}
	s, _ := toolSchemas.LoadOrStore(key, schemaOf[T](replace))
	return s.(*jsonschema.Schema)
}

// annotations builds the hints a client shows before it asks to run a tool. The
// MCP default for a write is destructive, so a tool that is not says so.
func annotations(readOnly, destructive bool) *sdk.ToolAnnotations {
	closed := false
	a := &sdk.ToolAnnotations{ReadOnlyHint: readOnly, OpenWorldHint: &closed}
	if !readOnly {
		a.DestructiveHint = &destructive
	}
	return a
}

// WithTitle is hints with the tool's title set in them. A client may read the title from the tool or
// from its annotations, so both carry the same one. The hints given are not changed.
func WithTitle(hints *sdk.ToolAnnotations, title string) *sdk.ToolAnnotations {
	titled := *hints
	titled.Title = title
	return &titled
}

// newTool is a tool's listing: its name, the title a person sees, what it does, and its hints.
func newTool(name, title, description string, hints *sdk.ToolAnnotations) *sdk.Tool {
	return &sdk.Tool{Name: name, Title: title, Description: description, Annotations: WithTitle(hints, title)}
}

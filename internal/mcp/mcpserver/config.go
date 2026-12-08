// Package mcpserver is the project MCP service: a Streamable HTTP MCP server
// that is a pure OAuth resource server. It never issues tokens and holds no
// project secret. The project's own gateway verifies every token and answers
// with the caller's Studio role and capability set, and the service shows and
// runs only the tools that role may use.
package mcpserver

// MCPPath is where the Streamable HTTP endpoint is served.
const MCPPath = "/mcp"

// MetadataPath is the well-known prefix of RFC 9728 Protected Resource Metadata.
const MetadataPath = "/.well-known/oauth-protected-resource"

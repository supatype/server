// Package invalidationtest has stand-ins for restcache.Invalidation, for tests of everything about
// the cache except how it learns that a table changed.
package invalidationtest

// Static is an Invalidation under which nothing ever changes: every answer depends on the same part.
type Static struct{}

// Dependencies reports a part that never changes.
func (Static) Dependencies(string, []string) (part, reason string) { return "static", "" }

// Down is an Invalidation whose feed is not live.
type Down struct{ Reason string }

// Dependencies reports the reason the cache must be bypassed.
func (d Down) Dependencies(string, []string) (part, reason string) { return "", d.Reason }

// Recording keeps what it was asked and answers with Part, so a test can see which tables the cache
// said an answer depends on.
type Recording struct {
	Part   string
	Schema string
	Tables []string
}

// Dependencies records the call.
func (r *Recording) Dependencies(schema string, tables []string) (part, reason string) {
	r.Schema, r.Tables = schema, append([]string(nil), tables...)
	return r.Part, ""
}

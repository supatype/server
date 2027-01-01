// Package spec holds the compiled description of an integration: the Go mirror of the JSON the
// CLI writes into the route manifest under the keys "integrations", "sources" and "erasure".
//
// It imports nothing under internal/, so the manifest package can carry these types without a
// cycle. Field names match the JSON tags the CLI writes; the tags are the contract.
package spec

import (
	"encoding/json"
	"regexp"
	"slices"
)

// SecretRef names the environment variables that hold a secret: one name, or two during a
// rotation (current first, previous second). It never holds the value.
type SecretRef struct {
	Env []string `json:"env"`
}

// Locator says where a value sits in an inbound request: a header, or a path in the body.
// Unsigned is only meaningful on the tenant locator of an events block.
type Locator struct {
	Header   string `json:"header,omitempty"`
	Body     string `json:"body,omitempty"`
	Unsigned bool   `json:"unsigned,omitempty"`
}

// Integration is one compiled definition, keyed by Name in the manifest.
type Integration struct {
	Name          string                 `json:"name"`
	TenantPattern string                 `json:"tenantPattern,omitempty"`
	SignIn        *SignIn                `json:"signIn,omitempty"`
	Events        *Events                `json:"events,omitempty"`
	Connection    *Connection            `json:"connection,omitempty"`
	Erasure       map[string]ErasureRule `json:"erasure,omitempty"`

	// tenantRe is TenantPattern compiled and anchored, set when FromManifest builds the Set.
	tenantRe *regexp.Regexp
}

// Verify says how a token's signature is checked.
type Verify struct {
	Alg     string     `json:"alg"`
	Secret  *SecretRef `json:"secret,omitempty"`
	JWKSURL string     `json:"jwksUrl,omitempty"`
}

// SignIn is how a user of an outside service signs in with a token that service issued.
type SignIn struct {
	Verify   Verify            `json:"verify"`
	Issuer   string            `json:"issuer"`
	Audience Value             `json:"audience"`
	Tenant   string            `json:"tenant,omitempty"`
	Subject  []string          `json:"subject"`
	Claims   map[string]string `json:"claims,omitempty"`
	// FixedClaims maps app_metadata.<name> to a literal string written on every exchange, whatever
	// the token carries. The values are the project's configuration, not token input, so role and
	// roles may be set; a destination may not also appear in Claims.
	FixedClaims            map[string]string `json:"fixedClaims,omitempty"`
	SessionLifetimeSeconds int               `json:"sessionLifetimeSeconds"`
	LeewaySeconds          int               `json:"leewaySeconds"`
}

// Signature says how an inbound event's signature is checked.
type Signature struct {
	Style            string    `json:"style"`
	Header           string    `json:"header"`
	Prefix           string    `json:"prefix,omitempty"`
	Secret           SecretRef `json:"secret"`
	ToleranceSeconds int       `json:"toleranceSeconds,omitempty"`
}

// Events is how the integration receives signed events.
type Events struct {
	Signature   Signature         `json:"signature"`
	ID          Locator           `json:"id"`
	Topic       Locator           `json:"topic"`
	Tenant      *Locator          `json:"tenant,omitempty"`
	KeepHeaders []string          `json:"keepHeaders"`
	MaxBytes    int64             `json:"maxBytes"`
	Handlers    map[string]string `json:"handlers,omitempty"`
}

// Form is a set of form fields sent to the outside service.
type Form struct {
	Form map[string]Value `json:"form"`
}

// Renew is how a key is renewed before it expires.
type Renew struct {
	Form             map[string]Value `json:"form"`
	BeforeSeconds    int              `json:"beforeSeconds"`
	KeepAliveSeconds int              `json:"keepAliveSeconds,omitempty"`
	FinalStatus      []int            `json:"finalStatus"`
}

// ResponsePaths are the paths in a key response that carry each part.
type ResponsePaths struct {
	Key              string `json:"key"`
	ExpiresIn        string `json:"expiresIn"`
	Renewal          string `json:"renewal"`
	RenewalExpiresIn string `json:"renewalExpiresIn"`
	Scopes           string `json:"scopes"`
}

// Apply says how a key is put on an outgoing request.
type Apply struct {
	Header string `json:"header"`
	Format string `json:"format"`
}

// Budget says how the outside service reports how many calls are left.
type Budget struct {
	Style     string `json:"style"`
	Path      string `json:"path,omitempty"`
	Remaining string `json:"remaining,omitempty"`
	Reset     string `json:"reset,omitempty"`
}

// Connection is how the server holds a key to call the outside service.
type Connection struct {
	Obtain   string        `json:"obtain"`
	KeyURL   string        `json:"keyUrl,omitempty"`
	Exchange *Form         `json:"exchange,omitempty"`
	Renew    *Renew        `json:"renew,omitempty"`
	Swap     *Form         `json:"swap,omitempty"`
	Response ResponsePaths `json:"response"`
	Key      *SecretRef    `json:"key,omitempty"`
	BaseURL  string        `json:"baseUrl"`
	Apply    Apply         `json:"apply"`
	Budget   *Budget       `json:"budget,omitempty"`
	Session  *Session      `json:"session,omitempty"`
	// Setup is the hook that checks a pasted key and prepares the outside service for it, and undoes
	// that again. Only for obtain pasted, and only the server calls it.
	Setup string `json:"setup,omitempty"`
	// CatchUp keeps the project's rows in step with the outside service through a hook.
	CatchUp *CatchUp `json:"catchUp,omitempty"`
	// Display is what Studio shows a person who is about to paste a key: the service's name, where to
	// make the key and what it must be allowed to do. The server passes it on and never reads it.
	Display json.RawMessage `json:"display,omitempty"`
	// SiteAddress asks the person for the address of the project's own site, which the service sends
	// people back to. Functions get it with the key.
	SiteAddress bool `json:"siteAddress,omitempty"`
}

// ObtainPasted is the obtain style of a key a person pastes into Studio.
const ObtainPasted = "pasted"

// CatchUp is a hook the server calls page by page, once after the key is connected and then every
// EverySeconds, so nothing an event was lost for stays wrong.
type CatchUp struct {
	Handler      string `json:"handler"`
	EverySeconds int    `json:"everySeconds"`
}

// Session is a lookup made once after a sign-in, with the tenant's stored key, to learn values the
// sign-in token does not carry. Each Claims key names a field of the user's app_metadata
// ("app_metadata.<name>") and each value is the path in the answer that holds it.
type Session struct {
	Request RequestSpec       `json:"request"`
	Claims  map[string]string `json:"claims"`
}

// BodyPath is a path in the signed body of an event.
type BodyPath struct {
	Body string `json:"body"`
}

// ErasureRule is what an erasure topic does. Exactly one of EraseSubject, EraseTenant and
// RemoveConnection is set. The other fields guard the event:
//   - Tenant reads the tenant from the signed body, which makes an unsigned header tenant usable.
//   - Requires lists body paths that must be present, Forbids body paths that must be absent, so a
//     signed body of one topic cannot be passed off as another (the topic header is not signed).
//   - EraseSubjectFallback is the body path whose value identifies the subject when the
//     EraseSubject path is missing. It goes with EraseSubject only.
type ErasureRule struct {
	EraseSubject         string    `json:"eraseSubject,omitempty"`
	EraseTenant          bool      `json:"eraseTenant,omitempty"`
	RemoveConnection     bool      `json:"removeConnection,omitempty"`
	Tenant               *BodyPath `json:"tenant,omitempty"`
	Requires             []string  `json:"requires,omitempty"`
	Forbids              []string  `json:"forbids,omitempty"`
	EraseSubjectFallback string    `json:"eraseSubjectFallback,omitempty"`
}

// Clone returns a deep copy.
func (r ErasureRule) Clone() ErasureRule {
	if r.Tenant != nil {
		t := *r.Tenant
		r.Tenant = &t
	}
	r.Requires = slices.Clone(r.Requires)
	r.Forbids = slices.Clone(r.Forbids)
	return r
}

// Version says where a row's version sits: a path in the object, in the event envelope, or a header.
// Exactly one field is set.
type Version struct {
	Path     string `json:"path,omitempty"`
	Envelope string `json:"envelope,omitempty"`
	Header   string `json:"header,omitempty"`
}

// SourceColumns names the columns that hold a synced row's key parts.
type SourceColumns struct {
	ID      string `json:"id"`
	Tenant  string `json:"tenant,omitempty"`
	Version string `json:"version,omitempty"`
	// FromSession maps a column to the name of a session value (the app_metadata name without its
	// prefix) that the tenant's connection holds. Every row written for the tenant gets it.
	FromSession map[string]string `json:"fromSession,omitempty"`
}

// ChildColumns names the key columns of a child table.
type ChildColumns struct {
	ID          string            `json:"id"`
	Tenant      string            `json:"tenant,omitempty"`
	FromSession map[string]string `json:"fromSession,omitempty"`
}

// Child is a list inside the object that lands in a table of its own.
type Child struct {
	Path         string            `json:"path"`
	Table        string            `json:"table"`
	ParentColumn string            `json:"parentColumn"`
	ID           string            `json:"id"`
	Columns      ChildColumns      `json:"columns"`
	Map          map[string]string `json:"map"`
	Keep         string            `json:"keep,omitempty"`
}

// RequestSpec is a call to the outside service.
type RequestSpec struct {
	Method    string                     `json:"method"`
	Path      string                     `json:"path"`
	GraphQL   string                     `json:"graphql,omitempty"`
	Variables map[string]json.RawMessage `json:"variables,omitempty"`
	// Body is a JSON body sent as it is when GraphQL is empty.
	Body json.RawMessage `json:"body,omitempty"`
}

// PageSpec says how a listing is paged. Which fields are set depends on Style.
type PageSpec struct {
	Style    string `json:"style"`
	PageInfo string `json:"pageInfo,omitempty"`
	Variable string `json:"variable,omitempty"`
	Param    string `json:"param,omitempty"`
}

// ShapeSpec maps the outside service's list or refetch answer to the same columns as Source.Map.
type ShapeSpec struct {
	ID      string            `json:"id,omitempty"`
	Version string            `json:"version,omitempty"`
	Map     map[string]string `json:"map,omitempty"`
	// Children reads a source child from this answer's own layout, keyed by the child's table.
	Children map[string]ShapeChild `json:"children,omitempty"`
}

// ShapeChild is where one child's list sits in a list or refetch answer. Path replaces the child's
// path; ID and Map replace the child's when given and the child keeps its own when they are empty.
type ShapeChild struct {
	Path string            `json:"path"`
	ID   string            `json:"id,omitempty"`
	Map  map[string]string `json:"map,omitempty"`
}

// Refetch reads the row by id from the outside service before it is saved.
type Refetch struct {
	Request RequestSpec `json:"request"`
	At      string      `json:"at"`
	Shape   *ShapeSpec  `json:"shape,omitempty"`
}

// Listing is a paged read of every row, for the first copy.
type Listing struct {
	Request RequestSpec `json:"request"`
	Items   string      `json:"items"`
	Page    PageSpec    `json:"page"`
	Shape   *ShapeSpec  `json:"shape,omitempty"`
}

// Changes is how rows changed since the last pass are found. Cursor belongs to "updated-since",
// WindowSeconds to "event-list".
type Changes struct {
	Style         string      `json:"style"`
	Request       RequestSpec `json:"request"`
	Items         string      `json:"items"`
	Page          PageSpec    `json:"page"`
	Cursor        string      `json:"cursor,omitempty"`
	WindowSeconds int         `json:"windowSeconds,omitempty"`
	Shape         *ShapeSpec  `json:"shape,omitempty"`
}

// ChangesUpdatedSince is the changes style that lists the records updated since a point in time.
const (
	ChangesUpdatedSince = "updated-since"
	// ChangesEventList is named in the types but not built: it validates and is skipped with a log line.
	ChangesEventList = "event-list"
)

// Listing is the paged read of an "updated-since" changes block, read like a first copy.
func (ch *Changes) Listing() *Listing {
	return &Listing{Request: ch.Request, Items: ch.Items, Page: ch.Page, Shape: ch.Shape}
}

// Source is one model's link to an integration, keyed by table in the manifest.
type Source struct {
	Model       string            `json:"model"`
	Integration string            `json:"integration"`
	Root        string            `json:"root,omitempty"`
	ID          string            `json:"id"`
	Version     *Version          `json:"version,omitempty"`
	Columns     SourceColumns     `json:"columns"`
	Save        []string          `json:"save"`
	Remove      []string          `json:"remove"`
	Map         map[string]string `json:"map"`
	Keep        string            `json:"keep,omitempty"`
	Children    []Child           `json:"children,omitempty"`
	Refetch     *Refetch          `json:"refetch,omitempty"`
	Transform   string            `json:"transform,omitempty"`
	FirstCopy   *Listing          `json:"firstCopy,omitempty"`
	Changes     *Changes          `json:"changes,omitempty"`
}

// Erasure is a model's personal data columns, keyed by table in the manifest.
type Erasure struct {
	Tenant   string   `json:"tenant,omitempty"`
	Subject  string   `json:"subject,omitempty"`
	Personal []string `json:"personal"`
	// SubjectFallback is the column a fallback erasure matches when the event names no subject.
	// A model without it is left alone by such an erasure.
	SubjectFallback string `json:"subjectFallback,omitempty"`
}

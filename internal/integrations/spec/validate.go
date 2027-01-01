package spec

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Size limits for an inbound event body.
const (
	DefaultMaxBytes int64 = 5 << 20
	MaxBytesCeiling int64 = 20 << 20
)

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)

// SignatureStyles are the inbound event signature styles a definition may name. It is the one list:
// validation accepts these and the events package maps each to the code that checks it.
var SignatureStyles = []string{"hmac-base64", "hmac-hex", "timestamp-hmac-hex"}

// Names the compiled JSON may use. Kinds the server does not build yet still validate.
var (
	obtainKinds       = []string{"token-exchange", "oauth-code", "static", ObtainPasted}
	budgetStyles      = []string{"body", "headers", "back-off"}
	verifyAlgs        = []string{"HS256", "RS256", "ES256"}
	pageStyles        = []string{PageGraphQLCursor, PageIDCursor, PageLinkHeader, PageSingle}
	changesPageStyles = []string{PageGraphQLCursor, PageIDCursor, PageLinkHeader}
)

// Page styles of a listing. graphql-cursor and single are built; the others validate and are
// skipped with a log line (contract section 0).
const (
	PageGraphQLCursor = "graphql-cursor"
	PageIDCursor      = "id-cursor"
	PageLinkHeader    = "link-header"
	// PageSingle reads one object at the items path once, with no page info and no cursor.
	PageSingle = "single"
)

// validateListing checks the parts of a first copy listing the server relies on.
func validateListing(name string, req RequestSpec, items string, page PageSpec) error {
	return validateListingStyles(name, req, items, page, pageStyles)
}

// validateChangesListing checks the parts of a changes listing the server relies on.
func validateChangesListing(name string, req RequestSpec, items string, page PageSpec) error {
	return validateListingStyles(name, req, items, page, changesPageStyles)
}

func validateListingStyles(name string, req RequestSpec, items string, page PageSpec, styles []string) error {
	if !slices.Contains(styles, page.Style) {
		if page.Style == PageSingle {
			return fmt.Errorf("%s.page: single is only available for a first copy", name)
		}
		return fmt.Errorf("%s.page: unknown style %q", name, page.Style)
	}
	if req.Path == "" && req.GraphQL == "" {
		return fmt.Errorf("%s.request: needs a path or a graphql query", name)
	}
	if items == "" {
		return fmt.Errorf("%s.items: needs the path of the list in the answer", name)
	}
	if page.Style == PageGraphQLCursor && (page.PageInfo == "" || page.Variable == "") {
		return fmt.Errorf("%s.page: graphql-cursor needs pageInfo and variable", name)
	}
	return nil
}

// Validate reports every problem with one integration. name is the manifest key it sits under.
func (it Integration) Validate(name string) error {
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	if !namePattern.MatchString(it.Name) {
		add(fmt.Errorf("name %q does not match %s", it.Name, namePattern))
	}
	if it.Name != name {
		add(fmt.Errorf("name %q does not match its manifest key %q", it.Name, name))
	}
	add(it.validateTenantPattern())
	add(it.SignIn.validate())
	add(it.Events.validate())
	add(it.validateEventTenant())
	add(it.Connection.validate())
	add(it.validatePasted())
	add(it.validateErasure())
	return errors.Join(errs...)
}

// validateEventTenant refuses a tenant read from a header unless the definition says so with the
// unsigned flag: no signature style covers a header, so such a tenant is never verified.
func (it Integration) validateEventTenant() error {
	if it.Events == nil || it.Events.Tenant == nil {
		return nil
	}
	if it.Events.Tenant.Header != "" && !it.Events.Tenant.Unsigned {
		return fmt.Errorf("integration %q: events.tenant is read from header %q, which the signature does not cover; set unsigned: true to accept it only for tenants with a stored connection",
			it.Name, it.Events.Tenant.Header)
	}
	return nil
}

// templates lists every URL template that may carry {tenant}.
func (it Integration) templates() []string {
	var out []string
	if c := it.Connection; c != nil {
		out = append(out, c.KeyURL, c.BaseURL)
		for _, f := range []*Form{c.Exchange, c.Swap} {
			if f != nil {
				out = append(out, literalValues(f.Form)...)
			}
		}
		if c.Renew != nil {
			out = append(out, literalValues(c.Renew.Form)...)
		}
		if c.Session != nil {
			out = append(out, c.Session.Request.Path)
		}
	}
	return out
}

func literalValues(in map[string]Value) []string {
	var out []string
	for _, v := range in {
		if v.Secret == nil {
			out = append(out, v.Literal)
		}
	}
	return out
}

func (it Integration) validateTenantPattern() error {
	if it.TenantPattern != "" {
		if _, err := regexp.Compile(it.TenantPattern); err != nil {
			return fmt.Errorf("tenantPattern: %w", err)
		}
	}
	for _, tmpl := range it.templates() {
		names, err := Placeholders(tmpl)
		if err != nil {
			return err
		}
		if slices.Contains(names, VarTenant) && it.TenantPattern == "" {
			return fmt.Errorf("%q uses {tenant} but the integration has no tenantPattern", tmpl)
		}
	}
	return nil
}

func (s *SignIn) validate() error {
	if s == nil {
		return nil
	}
	if err := s.Verify.validate(); err != nil {
		return fmt.Errorf("signIn.verify: %w", err)
	}
	switch {
	case s.Issuer == "":
		return errors.New("signIn.issuer is empty")
	case len(s.Subject) == 0:
		return errors.New("signIn.subject names no path")
	case s.SessionLifetimeSeconds <= 0 || s.LeewaySeconds < 0:
		return errors.New("signIn lifetimes must be positive")
	}
	if s.Audience.Secret != nil {
		if err := s.Audience.Secret.Check(); err != nil {
			return fmt.Errorf("signIn.audience: %w", err)
		}
	}
	return nil
}

func (v Verify) validate() error {
	if !slices.Contains(verifyAlgs, v.Alg) {
		return fmt.Errorf("unknown alg %q", v.Alg)
	}
	if v.Alg == "HS256" {
		if v.Secret == nil {
			return errors.New("HS256 needs a secret")
		}
		return v.Secret.Check()
	}
	if v.JWKSURL == "" {
		return fmt.Errorf("%s needs a jwksUrl", v.Alg)
	}
	return nil
}

func (e *Events) validate() error {
	if e == nil {
		return nil
	}
	if !slices.Contains(SignatureStyles, e.Signature.Style) {
		return fmt.Errorf("events.signature: unknown style %q", e.Signature.Style)
	}
	if e.Signature.Header == "" {
		return errors.New("events.signature.header is empty")
	}
	if err := e.Signature.Secret.Check(); err != nil {
		return fmt.Errorf("events.signature.secret: %w", err)
	}
	if e.MaxBytes < 0 || e.MaxBytes > MaxBytesCeiling {
		return fmt.Errorf("events.maxBytes %d is outside 0..%d", e.MaxBytes, MaxBytesCeiling)
	}
	return e.validateLocators()
}

func (e *Events) validateLocators() error {
	for name, loc := range map[string]*Locator{"id": &e.ID, "topic": &e.Topic, "tenant": e.Tenant} {
		if loc == nil {
			continue
		}
		if (loc.Header == "") == (loc.Body == "") {
			return fmt.Errorf("events.%s names exactly one of header or body", name)
		}
	}
	if e.Tenant != nil && e.Tenant.Unsigned && e.Tenant.Header == "" {
		return errors.New("events.tenant.unsigned needs a header locator")
	}
	return nil
}

// EffectiveMaxBytes is the body cap, with the default for an unset one.
func (e *Events) EffectiveMaxBytes() int64 {
	if e == nil || e.MaxBytes <= 0 {
		return DefaultMaxBytes
	}
	return e.MaxBytes
}

func (c *Connection) validate() error {
	if c == nil {
		return nil
	}
	if !slices.Contains(obtainKinds, c.Obtain) {
		return fmt.Errorf("connection: unknown obtain %q", c.Obtain)
	}
	if c.BaseURL == "" {
		return errors.New("connection.baseUrl is empty")
	}
	if c.Obtain == "static" {
		if c.Key == nil {
			return errors.New("connection: obtain static needs a key")
		}
		if err := c.Key.Check(); err != nil {
			return fmt.Errorf("connection.key: %w", err)
		}
	}
	if c.Budget != nil && !slices.Contains(budgetStyles, c.Budget.Style) {
		return fmt.Errorf("connection.budget: unknown style %q", c.Budget.Style)
	}
	return c.Session.validate()
}

// minCatchUpSeconds keeps a catch-up from reading a whole account over and over.
const minCatchUpSeconds = 3600

// validatePasted checks a connection whose key a person pastes. The project has one such key, so
// there is no tenant, and the setup hook is what makes sure the key is right before it is kept.
func (it Integration) validatePasted() error {
	c := it.Connection
	if c == nil {
		return nil
	}
	if c.Obtain != ObtainPasted {
		if c.Setup != "" || c.CatchUp != nil || c.SiteAddress {
			return errors.New("connection: setup, catchUp and siteAddress need obtain pasted")
		}
		return nil
	}
	switch {
	case c.Setup == "":
		return errors.New("connection: obtain pasted needs a setup hook")
	case it.TenantPattern != "":
		return errors.New("connection: obtain pasted holds one key for the project, so tenantPattern does not apply")
	case c.CatchUp != nil && c.CatchUp.Handler == "":
		return errors.New("connection.catchUp needs a handler")
	case c.CatchUp != nil && c.CatchUp.EverySeconds < minCatchUpSeconds:
		return fmt.Errorf("connection.catchUp.everySeconds must be at least %d", minCatchUpSeconds)
	}
	return nil
}

// SessionClaimPrefix starts every key of a session's claims: the values land in app_metadata only.
const SessionClaimPrefix = "app_metadata."

func (s *Session) validate() error {
	if s == nil {
		return nil
	}
	if s.Request.Path == "" {
		return errors.New("connection.session.request.path is empty")
	}
	switch strings.ToUpper(s.Request.Method) {
	case "", "GET", "POST":
	default:
		return fmt.Errorf("connection.session.request.method %q is not GET or POST", s.Request.Method)
	}
	if _, err := Placeholders(s.Request.Path); err != nil {
		return fmt.Errorf("connection.session.request.path: %w", err)
	}
	if len(s.Claims) == 0 {
		return errors.New("connection.session names no claims")
	}
	for claim, path := range s.Claims {
		if !strings.HasPrefix(claim, SessionClaimPrefix) || len(claim) == len(SessionClaimPrefix) {
			return fmt.Errorf("connection.session.claims: %q must be %s<name>", claim, SessionClaimPrefix)
		}
		if path == "" {
			return fmt.Errorf("connection.session.claims: %q has no path", claim)
		}
	}
	return nil
}

// validateErasure checks every erasure rule, in topic order. A rule on an integration whose event
// tenant is unsigned must name the tenant's path in the signed body (contract decision 38).
func (it Integration) validateErasure() error {
	unsigned := it.Events != nil && it.Events.Tenant != nil && it.Events.Tenant.Unsigned
	var errs []error
	for _, topic := range slices.Sorted(maps.Keys(it.Erasure)) {
		errs = append(errs, it.Erasure[topic].validate(topic, unsigned))
	}
	return errors.Join(errs...)
}

func (r ErasureRule) validate(topic string, unsigned bool) error {
	set := 0
	for _, on := range []bool{r.EraseSubject != "", r.EraseTenant, r.RemoveConnection} {
		if on {
			set++
		}
	}
	switch {
	case set != 1:
		return fmt.Errorf("erasure %q sets %d operations, want exactly one", topic, set)
	case r.EraseSubjectFallback != "" && r.EraseSubject == "":
		return fmt.Errorf("erasure %q: eraseSubjectFallback needs eraseSubject", topic)
	case r.Tenant != nil && r.Tenant.Body == "":
		return fmt.Errorf("erasure %q: tenant.body is empty, it must be a path in the body", topic)
	case unsigned && r.Tenant == nil:
		return fmt.Errorf("erasure %q needs tenant.body: this integration reads its tenant from a header the signature does not cover", topic)
	}
	for _, list := range []struct {
		name  string
		paths []string
	}{{"requires", r.Requires}, {"forbids", r.Forbids}} {
		if slices.Contains(list.paths, "") {
			return fmt.Errorf("erasure %q: %s has an empty path", topic, list.name)
		}
	}
	return nil
}

// Validate reports every problem with one source. table is the manifest key it sits under.
func (s Source) Validate(table string) error {
	switch {
	case table == "":
		return errors.New("source has no table")
	case s.Model == "" || s.Integration == "":
		return errors.New("source needs a model and an integration")
	case s.ID == "" || s.Columns.ID == "":
		return errors.New("source needs an id path and an id column")
	case len(s.Map) == 0:
		return errors.New("source maps no columns")
	}
	if v := s.Version; v != nil && countSet(v.Path, v.Envelope, v.Header) != 1 {
		return errors.New("source.version sets exactly one of path, envelope, header")
	}
	if fc := s.FirstCopy; fc != nil {
		if err := validateListing("firstCopy", fc.Request, fc.Items, fc.Page); err != nil {
			return err
		}
	}
	if err := s.validateSessionColumns(); err != nil {
		return err
	}
	if err := s.validateShapes(); err != nil {
		return err
	}
	return s.Changes.validate()
}

// validate checks a changes block. A style the server does not build still validates when its
// own fields are there, so the push can name it and the server can log that it is skipped.
func (ch *Changes) validate() error {
	if ch == nil {
		return nil
	}
	switch ch.Style {
	case ChangesUpdatedSince:
		if ch.Cursor == "" {
			return errors.New("changes.cursor: updated-since needs the path of each record's update time")
		}
	case ChangesEventList:
		if ch.WindowSeconds <= 0 {
			return errors.New("changes.windowSeconds: event-list needs a window")
		}
	default:
		return fmt.Errorf("changes: unknown style %q", ch.Style)
	}
	return validateChangesListing("changes", ch.Request, ch.Items, ch.Page)
}

func countSet(values ...string) int {
	n := 0
	for _, v := range values {
		if v != "" {
			n++
		}
	}
	return n
}

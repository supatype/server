package spec

import (
	"maps"
	"slices"
)

// The clone functions copy every map, slice and pointer, so one tenant's manifest reload cannot
// write into what another tenant's in-flight request is reading.

// CloneIntegrations deep-copies a manifest's integrations map. An empty map clones to nil.
func CloneIntegrations(in map[string]Integration) map[string]Integration {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]Integration, len(in))
	for name, it := range in {
		out[name] = it.Clone()
	}
	return out
}

// CloneSources deep-copies a manifest's sources map. An empty map clones to nil.
func CloneSources(in map[string]Source) map[string]Source {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]Source, len(in))
	for table, src := range in {
		out[table] = src.Clone()
	}
	return out
}

// CloneErasures deep-copies a manifest's erasure map. An empty map clones to nil.
func CloneErasures(in map[string]Erasure) map[string]Erasure {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]Erasure, len(in))
	for table, e := range in {
		e.Personal = slices.Clone(e.Personal)
		out[table] = e
	}
	return out
}

func cloneRules(in map[string]ErasureRule) map[string]ErasureRule {
	if in == nil {
		return nil
	}
	out := make(map[string]ErasureRule, len(in))
	for topic, r := range in {
		out[topic] = r.Clone()
	}
	return out
}

func cloneRef(r *SecretRef) *SecretRef {
	if r == nil {
		return nil
	}
	return &SecretRef{Env: slices.Clone(r.Env)}
}

func cloneValues(in map[string]Value) map[string]Value {
	if in == nil {
		return nil
	}
	out := make(map[string]Value, len(in))
	for k, v := range in {
		v.Secret = cloneRef(v.Secret)
		out[k] = v
	}
	return out
}

func cloneForm(f *Form) *Form {
	if f == nil {
		return nil
	}
	return &Form{Form: cloneValues(f.Form)}
}

// Clone returns a deep copy.
func (it Integration) Clone() Integration {
	it.SignIn = it.SignIn.clone()
	it.Events = it.Events.clone()
	it.Connection = it.Connection.clone()
	it.Erasure = cloneRules(it.Erasure)
	return it
}

func (s *SignIn) clone() *SignIn {
	if s == nil {
		return nil
	}
	c := *s
	c.Verify.Secret = cloneRef(s.Verify.Secret)
	c.Audience.Secret = cloneRef(s.Audience.Secret)
	c.Subject = slices.Clone(s.Subject)
	c.Claims = maps.Clone(s.Claims)
	c.FixedClaims = maps.Clone(s.FixedClaims)
	return &c
}

func (e *Events) clone() *Events {
	if e == nil {
		return nil
	}
	c := *e
	c.Signature.Secret = *cloneRef(&e.Signature.Secret)
	if e.Tenant != nil {
		tenant := *e.Tenant
		c.Tenant = &tenant
	}
	c.KeepHeaders = slices.Clone(e.KeepHeaders)
	c.Handlers = maps.Clone(e.Handlers)
	return &c
}

func (c *Connection) clone() *Connection {
	if c == nil {
		return nil
	}
	out := *c
	out.Exchange = cloneForm(c.Exchange)
	out.Swap = cloneForm(c.Swap)
	if c.Renew != nil {
		renew := *c.Renew
		renew.Form = cloneValues(c.Renew.Form)
		renew.FinalStatus = slices.Clone(c.Renew.FinalStatus)
		out.Renew = &renew
	}
	out.Key = cloneRef(c.Key)
	out.Display = slices.Clone(c.Display)
	if c.CatchUp != nil {
		catchUp := *c.CatchUp
		out.CatchUp = &catchUp
	}
	if c.Budget != nil {
		budget := *c.Budget
		out.Budget = &budget
	}
	if c.Session != nil {
		session := *c.Session
		session.Request = c.Session.Request.clone()
		session.Claims = maps.Clone(c.Session.Claims)
		out.Session = &session
	}
	return &out
}

// Clone returns a deep copy.
func (s Source) Clone() Source {
	if s.Version != nil {
		v := *s.Version
		s.Version = &v
	}
	s.Save = slices.Clone(s.Save)
	s.Remove = slices.Clone(s.Remove)
	s.Map = maps.Clone(s.Map)
	s.Columns.FromSession = maps.Clone(s.Columns.FromSession)
	s.Children = cloneChildren(s.Children)
	s.Refetch = s.Refetch.clone()
	s.FirstCopy = s.FirstCopy.clone()
	s.Changes = s.Changes.clone()
	return s
}

func cloneChildren(in []Child) []Child {
	if in == nil {
		return nil
	}
	out := slices.Clone(in)
	for i := range out {
		out[i].Map = maps.Clone(out[i].Map)
		out[i].Columns.FromSession = maps.Clone(out[i].Columns.FromSession)
	}
	return out
}

func (r RequestSpec) clone() RequestSpec {
	r.Body = slices.Clone(r.Body)
	r.Variables = maps.Clone(r.Variables)
	for k, v := range r.Variables {
		r.Variables[k] = slices.Clone(v)
	}
	return r
}

func (sh *ShapeSpec) clone() *ShapeSpec {
	if sh == nil {
		return nil
	}
	c := *sh
	c.Map = maps.Clone(sh.Map)
	c.Children = maps.Clone(sh.Children)
	for table, ch := range c.Children {
		ch.Map = maps.Clone(ch.Map)
		c.Children[table] = ch
	}
	return &c
}

func (r *Refetch) clone() *Refetch {
	if r == nil {
		return nil
	}
	c := *r
	c.Request = r.Request.clone()
	c.Shape = r.Shape.clone()
	return &c
}

func (l *Listing) clone() *Listing {
	if l == nil {
		return nil
	}
	c := *l
	c.Request = l.Request.clone()
	c.Shape = l.Shape.clone()
	return &c
}

func (ch *Changes) clone() *Changes {
	if ch == nil {
		return nil
	}
	c := *ch
	c.Request = ch.Request.clone()
	c.Shape = ch.Shape.clone()
	return &c
}

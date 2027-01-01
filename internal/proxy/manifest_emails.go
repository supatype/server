package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// Emails maps table name, then email name, to the declaration `supatype push` wrote from the
// project's `emails` block. An email name is unique across the project, so a lookup by name finds
// one declaration and its table.
type Emails map[string]map[string]ModelEmail

// ModelEmail is one declared email: when a record sends it, who gets it and which values its design
// may use.
type ModelEmail struct {
	Model  string   `json:"model"`
	Events []string `json:"events"`
	// When is what each column must hold, all of which must be so. Absent means always.
	When map[string]EmailCondition `json:"when,omitempty"`
	To   EmailTo                   `json:"to"`
	// Details maps a merge tag name to the column that fills it.
	Details map[string]string `json:"details"`
	// PerAddressPerDay is how many times one address may get this email in a day. Zero means the
	// server's own number.
	PerAddressPerDay int `json:"perAddressPerDay,omitempty"`
}

// EmailTo is a column of the record holding the address, or a variable holding a fixed one.
type EmailTo struct {
	Column string `json:"column,omitempty"`
	Env    string `json:"env,omitempty"`
}

// UnmarshalJSON accepts exactly one of column and env. Anything else is refused rather than read as
// a recipient nobody declared.
func (to *EmailTo) UnmarshalJSON(data []byte) error {
	type plain EmailTo
	var out plain
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil || (out.Column == "") == (out.Env == "") {
		return errors.New(`an email "to" must be { "column": name } or { "env": NAME }`)
	}
	*to = EmailTo(out)
	return nil
}

// EmailCondition is what one column must hold: a value to equal, or one or more of the checks below,
// all of which must be so.
type EmailCondition struct {
	// Eq is the value of a condition written as a plain value.
	Eq  EmailValue   `json:"-"`
	Neq EmailValue   `json:"neq,omitempty"`
	Gt  EmailValue   `json:"gt,omitempty"`
	Lt  EmailValue   `json:"lt,omitempty"`
	In  []EmailValue `json:"in,omitempty"`
	// Empty asks for no value or an empty text when true, and for a filled in one when false.
	Empty *bool `json:"empty,omitempty"`
}

type emailChecks EmailCondition

// UnmarshalJSON refuses a condition a sender could not check, so that it is never skipped.
func (c *EmailCondition) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return json.Unmarshal(data, &c.Eq)
	}
	var out emailChecks
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return fmt.Errorf(`an email "when" check cannot be read: %w`, err)
	}
	if out.Neq == nil && out.Gt == nil && out.Lt == nil && len(out.In) == 0 && out.Empty == nil {
		return errors.New(`an email "when" must check something: neq, gt, lt, in or empty`)
	}
	*c = EmailCondition(out)
	return nil
}

// MarshalJSON writes the condition as it was read.
func (c EmailCondition) MarshalJSON() ([]byte, error) {
	if c.Eq != nil {
		return c.Eq.MarshalJSON()
	}
	return json.Marshal(emailChecks(c))
}

func (c EmailCondition) clone() EmailCondition {
	c.Eq, c.Neq, c.Gt, c.Lt = slices.Clone(c.Eq), slices.Clone(c.Neq), slices.Clone(c.Gt), slices.Clone(c.Lt)
	c.In = slices.Clone(c.In)
	for i, value := range c.In {
		c.In[i] = slices.Clone(value)
	}
	return c
}

// EmailValue is one string, number or boolean of a `when` condition, kept as written so that a large
// number loses nothing.
type EmailValue json.RawMessage

// UnmarshalJSON refuses a value that cannot be compared with a column's.
func (v *EmailValue) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.IndexByte([]byte(`{[n`), data[0]) >= 0 {
		return errors.New(`an email "when" value must be a string, a number or a boolean`)
	}
	*v = slices.Clone(data)
	return nil
}

// MarshalJSON writes the value as it was read.
func (v EmailValue) MarshalJSON() ([]byte, error) { return json.RawMessage(v).MarshalJSON() }

// CloneEmails copies the declaration map so one manifest reload cannot change another's.
func CloneEmails(in Emails) Emails {
	if len(in) == 0 {
		return nil
	}
	out := make(Emails, len(in))
	for table, entries := range in {
		copied := make(map[string]ModelEmail, len(entries))
		for name, entry := range entries {
			copied[name] = cloneEmail(entry)
		}
		out[table] = copied
	}
	return out
}

func cloneEmail(e ModelEmail) ModelEmail {
	e.Events = slices.Clone(e.Events)
	e.Details = maps.Clone(e.Details)
	e.When = maps.Clone(e.When)
	for column, condition := range e.When {
		e.When[column] = condition.clone()
	}
	return e
}

// mergeEmails replaces the map wholesale, as webhooks does. Nil leaves it alone; an empty map
// clears it.
func mergeEmails(base, overlay *RouteManifest) {
	if overlay.Emails != nil {
		base.Emails = CloneEmails(overlay.Emails)
	}
}

// EmailNamed is the manifest's declaration for name, and the table it is on.
func (m *RouteManifest) EmailNamed(name string) (string, ModelEmail, bool) {
	if m == nil {
		return "", ModelEmail{}, false
	}
	for table, entries := range m.Emails {
		if found, present := entries[name]; present {
			return table, found, true
		}
	}
	return "", ModelEmail{}, false
}

// Names lists every declared email name in a stable order.
func (e Emails) Names() []string {
	var names []string
	for _, entries := range e {
		names = slices.AppendSeq(names, maps.Keys(entries))
	}
	slices.Sort(names)
	return names
}

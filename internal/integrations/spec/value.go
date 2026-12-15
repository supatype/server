package spec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// Value is a string that is either written out in the definition (Literal) or read from the
// environment (Secret). In JSON it is a plain string or {"env": ["NAME"]}.
type Value struct {
	Literal string
	Secret  *SecretRef
}

// UnmarshalJSON reads a string or a secret reference, and refuses anything else.
func (v *Value) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return errors.New("spec: empty value")
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return fmt.Errorf("spec: value: %w", err)
		}
		*v = Value{Literal: s}
		return nil
	}
	var ref SecretRef
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ref); err != nil {
		return fmt.Errorf("spec: value must be a string or {\"env\": [...]}: %w", err)
	}
	if len(ref.Env) == 0 {
		return errors.New("spec: value secret names no variable")
	}
	*v = Value{Secret: &ref}
	return nil
}

// MarshalJSON writes the form UnmarshalJSON reads.
func (v Value) MarshalJSON() ([]byte, error) {
	if v.Secret != nil {
		return json.Marshal(v.Secret)
	}
	return json.Marshal(v.Literal)
}

// Resolve returns the literal, or the secret's current value read through s.
func (v Value) Resolve(s Secrets) (string, error) {
	if v.Secret == nil {
		return v.Literal, nil
	}
	vals, err := v.Secret.Values(s)
	if err != nil {
		return "", err
	}
	return vals[0], nil
}

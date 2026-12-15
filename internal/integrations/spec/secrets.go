package spec

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/supatype/server/internal/config"
)

// EnvPrefix is put in front of every name a definition gives, so a definition cannot point the
// server at its own secrets (SUPATYPE_JWT_SECRET and the rest).
const EnvPrefix = config.IntegrationSecretPrefix

// maxSecretNames is how many names a secret may list: current, and previous during a rotation.
const maxSecretNames = 2

var secretNamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// ErrSecretMissing is returned when no value is set for a secret's current name. Handlers answer it
// as 503 secret_missing.
var ErrSecretMissing = errors.New("integration secret is not set")

// ErrBadSecretName is returned for a name that does not match the allowed pattern.
var ErrBadSecretName = errors.New("integration secret name is not allowed")

// Secrets reads a secret by the name a definition gave it.
type Secrets interface {
	// Lookup returns the value for name and whether one is set and not empty.
	Lookup(name string) (string, bool)
}

// SecretsFunc is a Secrets made from a lookup function.
type SecretsFunc func(name string) (string, bool)

// Lookup calls f.
func (f SecretsFunc) Lookup(name string) (string, bool) { return f(name) }

// EnvSecrets reads SUPATYPE_INTEGRATION_<NAME> through internal/config at the moment of use.
func EnvSecrets() Secrets { return SecretsFunc(config.IntegrationSecret) }

// ValidSecretName reports whether name may be named by a definition.
func ValidSecretName(name string) bool { return secretNamePattern.MatchString(name) }

// Check reports a ref that names no variable, too many, or a name that is not allowed. It never
// reads the environment.
func (r SecretRef) Check() error {
	if len(r.Env) == 0 || len(r.Env) > maxSecretNames {
		return fmt.Errorf("a secret names 1 or 2 variables, got %d", len(r.Env))
	}
	for _, name := range r.Env {
		if !ValidSecretName(name) {
			return fmt.Errorf("%w: %q", ErrBadSecretName, name)
		}
	}
	return nil
}

// Values returns the secret's values, current first. The previous one (during a rotation) is left
// out when it is not set; a missing current value is ErrSecretMissing. Callers try each in order.
func (r SecretRef) Values(s Secrets) ([]string, error) {
	if err := r.Check(); err != nil {
		return nil, err
	}
	var out []string
	for i, name := range r.Env {
		val, ok := s.Lookup(name)
		switch {
		case ok:
			out = append(out, val)
		case i == 0:
			return nil, fmt.Errorf("%w: %s%s", ErrSecretMissing, EnvPrefix, name)
		}
	}
	return out, nil
}

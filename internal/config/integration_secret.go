package config

import "os"

// IntegrationSecretPrefix is put in front of every secret name an integration definition gives, so
// a definition cannot point the server at its own settings (SUPATYPE_JWT_SECRET and the rest).
const IntegrationSecretPrefix = "SUPATYPE_INTEGRATION_"

// IntegrationSecret reads SUPATYPE_INTEGRATION_<name> at the moment of use, so a rotated value is
// picked up without a restart. An empty value counts as not set.
func IntegrationSecret(name string) (string, bool) {
	v, ok := os.LookupEnv(IntegrationSecretPrefix + name)
	return v, ok && v != ""
}

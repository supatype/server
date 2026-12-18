package config

import (
	"sort"
	"strings"
	"testing"

	"github.com/kelseyhightower/envconfig"
	"github.com/supatype/server/internal/conf"
)

// namesFor returns every variable envconfig would look up for spec, both the
// prefixed key and the bare fallback from an explicit tag.
func namesFor(prefix string, spec interface{}) map[string]bool {
	var sb strings.Builder
	if err := envconfig.Usagef(prefix, spec, &sb, "{{range .}}{{.Key}}\t{{.Alt}}\n{{end}}"); err != nil {
		panic(err)
	}
	out := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(sb.String()), "\n") {
		key, alt, _ := strings.Cut(strings.TrimSpace(line), "\t")
		for _, name := range []string{key, alt} {
			if name = strings.TrimSpace(name); name != "" {
				out[name] = true
			}
		}
	}
	return out
}

// The service loads two structs from one environment. A name claimed by both is
// a variable whose meaning depends on which struct you ask, and the two would
// drift apart silently.
//
// Five overlaps are deliberate, and each is a case where a second value would
// be a bug rather than a feature:
//
//	DATABASE_URL         the auth service and the admin pool are pointed at the
//	                     same database, and Config.SQLDSN states the precedence.
//	SUPATYPE_JWT_SECRET  the gateway verifies tokens the auth service issues, so
//	                     a second secret would mean rejecting its own tokens.
//	SUPATYPE_JWT_SECRET_PREVIOUS
//	                     the secret SUPATYPE_JWT_SECRET replaced, valid for a
//	                     rotation window. Both structs verify the same tokens, so
//	                     they must trust the same old secret until the same expiry.
//	SUPATYPE_JWT_AUD     the gateway refuses tokens that do not name the audience
//	                     the auth service issues them with, so a second value
//	                     would mean refusing every session.
//	SUPATYPE_MODE        one process runs in one mode. Only the default differs:
//	                     unset is dev to the gateway, and not dev to the auth
//	                     service, whose console mailer logs sign-in links only
//	                     when dev is asked for.
var deliberateOverlap = []string{"DATABASE_URL", "SUPATYPE_JWT_SECRET", "SUPATYPE_JWT_SECRET_PREVIOUS", "SUPATYPE_JWT_AUD", "SUPATYPE_MODE"}

func TestTheTwoConfigStructsDoNotFightOverAName(t *testing.T) {
	allowed := map[string]bool{}
	for _, name := range deliberateOverlap {
		allowed[name] = true
	}

	gateway := namesFor("", &Config{})
	auth := namesFor(conf.EnvPrefix, &conf.GlobalConfiguration{})

	var collisions []string
	for name := range auth {
		if gateway[name] && !allowed[name] {
			collisions = append(collisions, name)
		}
	}
	sort.Strings(collisions)

	if len(collisions) > 0 {
		t.Errorf("%d name(s) claimed by both config structs:\n  %s",
			len(collisions), strings.Join(collisions, "\n  "))
	}
}

// A guard on the guard: if the allowance stops matching reality, the test above
// is either hiding a collision or carrying a stale exception.
func TestTheAllowedOverlapIsStillReal(t *testing.T) {
	gateway := namesFor("", &Config{})
	auth := namesFor(conf.EnvPrefix, &conf.GlobalConfiguration{})
	for _, name := range deliberateOverlap {
		if !gateway[name] || !auth[name] {
			t.Errorf("%s is no longer claimed by both structs; drop the exception", name)
		}
	}
}

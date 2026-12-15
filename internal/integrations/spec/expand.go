package spec

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Placeholders a template may use. Anything else fails validation and Expand.
const (
	VarTenant       = "tenant"
	VarID           = "id"
	VarCursor       = "cursor"
	VarSince        = "since"
	VarSubjectToken = "subjectToken"
	VarKey          = "key"
	// VarRenewalKey is the stored renewal key. {key} is always the current access key.
	VarRenewalKey = "renewalKey" // #nosec G101 -- a placeholder name, not a credential
)

var knownVars = []string{VarTenant, VarID, VarCursor, VarSince, VarSubjectToken, VarKey, VarRenewalKey}

var placeholderPattern = regexp.MustCompile(`\{([A-Za-z][A-Za-z0-9]*)\}`)

// Placeholders lists the names a template uses, in order of first appearance, and fails on one that
// is not a known placeholder.
func Placeholders(tmpl string) ([]string, error) {
	var names []string
	for _, m := range placeholderPattern.FindAllStringSubmatch(tmpl, -1) {
		if !slices.Contains(knownVars, m[1]) {
			return nil, fmt.Errorf("unknown placeholder {%s} in %q", m[1], tmpl)
		}
		if !slices.Contains(names, m[1]) {
			names = append(names, m[1])
		}
	}
	return names, nil
}

// Expand fills a template from vars. A placeholder that is unknown, or known but not in vars, is an
// error, so a request is never sent with a hole in it.
func Expand(tmpl string, vars map[string]string) (string, error) {
	if _, err := Placeholders(tmpl); err != nil {
		return "", err
	}
	var missing []string
	out := placeholderPattern.ReplaceAllStringFunc(tmpl, func(match string) string {
		name := strings.Trim(match, "{}")
		val, ok := vars[name]
		if !ok {
			missing = append(missing, name)
		}
		return val
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("no value for placeholder {%s} in %q", missing[0], tmpl)
	}
	return out, nil
}

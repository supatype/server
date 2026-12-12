package gateway

import (
	"net/http"
	"regexp"
	"unicode/utf8"

	"github.com/supatype/server/internal/txwrite"
)

// The version settings of a nested write (Write-Rules-And-Aggregate-Versions-Plan sections 4.6, 4.7 and
// 8.7): how to bump the label, a summary of the change and the version the caller read. The route checks
// their shapes and puts them in the transaction as local settings before the first write, where the
// engine's deferred version trigger reads them. REST carries the same three as Supatype-* headers, which
// PostgREST hands the trigger as request.headers, so it needs nothing here.

const (
	settingVersionBump     = "supatype.version_bump"
	settingChangeSummary   = "supatype.change_summary"
	settingExpectedVersion = "supatype.expected_version"

	// maxChangeSummary is the most characters a change summary may have.
	maxChangeSummary = 2000
)

// The body fields the settings arrive in, which are also the column a refusal names.
const (
	fieldVersionBump     = "version_bump"
	fieldChangeSummary   = "change_summary"
	fieldExpectedVersion = "expected_version"
)

var (
	// expectedLabel is a semver label ("1.0.1"), expectedInteger the integer version of an unlabelled model.
	expectedLabel   = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	expectedInteger = regexp.MustCompile(`^\d+$`)
)

// versionSettings are the three values a nested body may carry. An empty one is not sent.
type versionSettings struct {
	bump, summary, expected string
}

// named is the first field the body set, "" when it set none.
func (v versionSettings) named() string {
	switch {
	case v.bump != "":
		return fieldVersionBump
	case v.summary != "":
		return fieldChangeSummary
	case v.expected != "":
		return fieldExpectedVersion
	}
	return ""
}

// validate refuses a value of the wrong shape, naming its field. The database checks them again.
func (v versionSettings) validate() *appRefusal {
	switch {
	case v.bump != "" && v.bump != "major" && v.bump != "minor" && v.bump != "patch":
		return &appRefusal{status: http.StatusBadRequest, code: "invalid_version_bump", column: fieldVersionBump, message: "version_bump is major, minor or patch"}
	case utf8.RuneCountInString(v.summary) > maxChangeSummary:
		return &appRefusal{status: http.StatusBadRequest, code: "change_summary_too_long", column: fieldChangeSummary, message: "change_summary is at most 2000 characters"}
	case v.expected != "" && !expectedLabel.MatchString(v.expected) && !expectedInteger.MatchString(v.expected):
		return &appRefusal{status: http.StatusBadRequest, code: "invalid_expected_version", column: fieldExpectedVersion, message: "expected_version is a version such as 1.0.1, or a whole number"}
	}
	return nil
}

// settings are the transaction-local settings to put in place, one per value sent.
func (v versionSettings) settings() []txwrite.Setting {
	var out []txwrite.Setting
	for _, s := range []txwrite.Setting{
		{Name: settingVersionBump, Value: v.bump},
		{Name: settingChangeSummary, Value: v.summary},
		{Name: settingExpectedVersion, Value: v.expected},
	} {
		if s.Value != "" {
			out = append(out, s)
		}
	}
	return out
}

// checkVersionSettings holds the body's settings to the route and the parent. A route that takes none
// (the app MCP's) refuses them as fields it does not expose, and a parent that keeps no versions has
// nothing to read them.
func checkVersionSettings(v versionSettings, rules nestedRules, parentVersioned bool) *appRefusal {
	field := v.named()
	switch {
	case field == "":
		return nil
	case !rules.versionSettings():
		return notExposed(http.StatusBadRequest, field)
	case !parentVersioned:
		return &appRefusal{status: http.StatusBadRequest, code: "not_versioned", column: field, message: "this model keeps no versions"}
	}
	return v.validate()
}

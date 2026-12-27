package platformmcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/supatype/server/internal/static"
)

// settingsInput names the environment whose effective settings get_project_settings reads.
type settingsInput struct{ onEnvironment }

// updateSettingInput is one setting change: the section and key, the new value, and whether the
// caller asks to unlock a config-owned key first (the owner-only action the control plane audits).
type updateSettingInput struct {
	onEnvironment
	Section string          `json:"section" jsonschema:"the settings section: appMcp, publishing, realtime or site"`
	Key     string          `json:"key" jsonschema:"the setting key within the section"`
	Value   json.RawMessage `json:"value" jsonschema:"the new value, in the type the setting takes: a boolean, string, whole number, list of roles, list of origins, or limits object"`
	Unlock  bool            `json:"unlock,omitempty" jsonschema:"true only when a project owner asked to take a config-owned setting over. Unlocks the key before writing; owner only and audited"`
}

// settingKeys are the settings each section accepts, in the order the contract lists them.
var settingKeys = map[string][]string{
	"appMcp": {
		"enabled", "name", "instructions", "consentUrl", "dynamicRegistration", "limits",
	},
	"publishing": {
		"draftVisibility", "previewDefaultTtl", "previewMaxRecordTtl",
		"previewMaxProjectTtl", "previewAllowProjectScope",
	},
	"realtime": {"channels", "recheckSeconds"},
	"site":     {"frameAncestors"},
}

// studioRoles are the roles a draftVisibility list may name.
var studioRoles = []string{"owner", "admin", "developer", "editor", "billing", "viewer"}

// limitKeys are the app MCP caps a limits object may set.
var limitKeys = []string{"perUserInFlight", "perUserPerMinute", "perProjectInFlight"}

const maxRecheckSeconds = 86400

// maxFrameAncestors is how many origins site.frameAncestors may list, as the control plane has it.
const maxFrameAncestors = 50

func settingsRequest(settingsInput) (deployRequest, error) {
	return deployRequest{method: http.MethodGet, path: "/settings"}, nil
}

func updateSettingRequest(in updateSettingInput) (deployRequest, error) {
	section, key, err := settingKeyOf(in.Section, in.Key)
	if err != nil {
		return deployRequest{}, err
	}
	if err := validateSettingValue(section, key, in.Value); err != nil {
		return deployRequest{}, err
	}
	path := "/settings/" + url.PathEscape(section) + "/" + url.PathEscape(key)
	body := struct {
		Value json.RawMessage `json:"value"`
	}{Value: bytes.TrimSpace(in.Value)}
	req := deployRequest{method: http.MethodPut, path: path, body: body}
	if in.Unlock {
		req.before = &deployRequest{method: http.MethodPost, path: path + "/unlock"}
	}
	return req, nil
}

func settingKeyOf(section, key string) (string, string, error) {
	section, key = strings.TrimSpace(section), strings.TrimSpace(key)
	allowed, ok := settingKeys[section]
	if !ok {
		return "", "", errors.New("section must be one of appMcp, publishing, realtime, site")
	}
	if !slices.Contains(allowed, key) {
		return "", "", fmt.Errorf("key %q is not a setting of %s (keys: %s)", key, section, strings.Join(allowed, ", "))
	}
	return section, key, nil
}

func validateSettingValue(section, key string, raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return fmt.Errorf("value is required for %s.%s", section, key)
	}
	switch section + "." + key {
	case "appMcp.enabled", "appMcp.dynamicRegistration", "publishing.previewAllowProjectScope":
		return validateBoolean(section+"."+key, raw)
	case "appMcp.name", "appMcp.instructions":
		return validateText(section+"."+key, raw)
	case "appMcp.consentUrl":
		return validateConsentURL(raw)
	case "appMcp.limits":
		return validateLimits(raw)
	case "publishing.draftVisibility":
		return validateRoles(raw)
	case "publishing.previewDefaultTtl", "publishing.previewMaxRecordTtl", "publishing.previewMaxProjectTtl":
		return validatePositiveInt(section+"."+key, raw)
	case "realtime.channels":
		return validateChannels(raw)
	case "realtime.recheckSeconds":
		return validateIntRange("realtime.recheckSeconds", raw, 1, maxRecheckSeconds)
	case "site.frameAncestors":
		return validateFrameAncestors(raw)
	default:
		return fmt.Errorf("%s.%s is not a setting", section, key)
	}
}

func validateBoolean(name string, raw json.RawMessage) error {
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("value for %s must be true or false", name)
	}
	return nil
}

func validateText(name string, raw json.RawMessage) error {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || strings.TrimSpace(value) == "" {
		return fmt.Errorf("value for %s must be a non-empty string", name)
	}
	return nil
}

func validateConsentURL(raw json.RawMessage) error {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return errors.New("value for appMcp.consentUrl must be a URL string")
	}
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil || u.Host == "" || u.User != nil {
		return errors.New("value for appMcp.consentUrl must be an absolute URL without credentials")
	}
	if u.Scheme == "https" || (u.Scheme == "http" && isLocalHost(u.Hostname())) {
		return nil
	}
	return errors.New("value for appMcp.consentUrl must be an https URL (http is allowed only on localhost)")
}

func isLocalHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1"
}

func validateLimits(raw json.RawMessage) error {
	var limits map[string]json.RawMessage
	if err := json.Unmarshal(raw, &limits); err != nil || limits == nil {
		return errors.New("value for appMcp.limits must be an object such as {\"perUserInFlight\":2}")
	}
	for key, value := range limits {
		if !slices.Contains(limitKeys, key) {
			return fmt.Errorf("appMcp.limits.%s is not a limit (limits: %s)", key, strings.Join(limitKeys, ", "))
		}
		if err := validatePositiveInt("appMcp.limits."+key, value); err != nil {
			return err
		}
	}
	return nil
}

func validateRoles(raw json.RawMessage) error {
	var roles []string
	if err := json.Unmarshal(raw, &roles); err != nil || roles == nil {
		return errors.New("value for publishing.draftVisibility must be a list of Studio roles")
	}
	seen := map[string]bool{}
	for _, role := range roles {
		if !slices.Contains(studioRoles, role) {
			return fmt.Errorf("publishing.draftVisibility role %q is not a Studio role (%s)", role, strings.Join(studioRoles, ", "))
		}
		if seen[role] {
			return fmt.Errorf("publishing.draftVisibility lists role %q twice", role)
		}
		seen[role] = true
	}
	return nil
}

func validatePositiveInt(name string, raw json.RawMessage) error {
	value, ok := integerOf(raw)
	if !ok || value < 1 {
		return fmt.Errorf("value for %s must be a whole number of at least 1", name)
	}
	return nil
}

func validateIntRange(name string, raw json.RawMessage, low, high int) error {
	value, ok := integerOf(raw)
	if !ok {
		return fmt.Errorf("value for %s must be a whole number from %d to %d", name, low, high)
	}
	if value < low || value > high {
		return fmt.Errorf("value for %s must be from %d to %d", name, low, high)
	}
	return nil
}

func integerOf(raw json.RawMessage) (int, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return 0, false
	}
	number, ok := value.(json.Number)
	if !ok || strings.ContainsAny(number.String(), ".eE") {
		return 0, false
	}
	parsed, err := strconv.Atoi(number.String())
	return parsed, err == nil
}

func validateChannels(raw json.RawMessage) error {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || (value != "open" && value != "declared") {
		return errors.New(`value for realtime.channels must be "open" or "declared"`)
	}
	return nil
}

func validateFrameAncestors(raw json.RawMessage) error {
	var origins []*string
	if err := json.Unmarshal(raw, &origins); err != nil || origins == nil {
		return errors.New("value for site.frameAncestors must be a list of origins such as https://example.com")
	}
	for _, origin := range origins {
		if origin == nil {
			return errors.New("value for site.frameAncestors must be a list of origins, without null")
		}
		if !static.ValidFrameAncestor(*origin) {
			return fmt.Errorf("site.frameAncestors entry %q is not a lower-case origin (https://example.com, with no path or trailing slash) or \"*\"", *origin)
		}
	}
	if len(origins) > maxFrameAncestors {
		return fmt.Errorf("site.frameAncestors may list at most %d origins", maxFrameAncestors)
	}
	return nil
}

// settingsTools are the config-only settings tools: reading effective settings and changing one key.
func settingsTools() []deployTool {
	return []deployTool{
		newDeployTool("get_project_settings", "Get project settings",
			"Read one environment's effective settings for appMcp (enabled, name, instructions, consentUrl, dynamicRegistration, limits), publishing (draftVisibility, previewDefaultTtl, previewMaxRecordTtl, previewMaxProjectTtl, previewAllowProjectScope), realtime (channels, recheckSeconds) and site (frameAncestors: the other sites whose pages may show the hosted site in a frame), with each key's source (config, studio or mcp) and whether a config-owned key is locked. A config-pushed value wins unless a project owner unlocked the key.",
			deployHints(true, false), settingsRequest),
		newDeployTool("update_project_setting", "Update a project setting",
			"Change one setting of one environment. Send section, key and value, in the type the setting takes: appMcp.enabled/dynamicRegistration booleans, appMcp.name/instructions/consentUrl strings, appMcp.limits an object of perUserInFlight, perUserPerMinute and perProjectInFlight whole numbers of at least 1; publishing.draftVisibility a list of Studio roles, publishing preview TTLs positive whole seconds and previewAllowProjectScope a boolean; realtime.channels \"open\" or \"declared\" and realtime.recheckSeconds a whole number from 1 to 86400; site.frameAncestors the whole list of lower-case origins (https://example.com, no path) that may show the hosted site in a frame, replacing the current list. The site itself and Studio always may, so an empty list means nobody else; \"*\" lets any site frame it and is only for when the person asked for that. A key owned by supatype.config.ts is refused config_locked: only a project owner may unlock it, by calling this tool again with unlock true and only when the person asked to take that key over from the config file. Changes apply to the environment at once.",
			deployHints(false, false), updateSettingRequest),
	}
}

// settingsAdvice is what the agent is told to do next for each settings refusal code.
var settingsAdvice = map[string]string{
	"config_locked": "This setting comes from supatype.config.ts and is locked. Ask a project owner to unlock it with update_project_setting and unlock true only if the person asked to change it here; otherwise change the config file and run supatype push.",
	"owner_only":    "Only a project owner may unlock a setting that supatype.config.ts owns. Ask an owner to do it, or change the value in the config file and run supatype push.",
}

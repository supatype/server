package spec

import (
	"fmt"
	"strings"
)

// validateFromSession checks one fromSession map: no column and no value name is empty. where names
// the place in the source, for the error.
func validateFromSession(where string, m map[string]string) error {
	for _, col := range sortedKeys(m) {
		switch {
		case col == "":
			return fmt.Errorf("%s.fromSession: a column name is empty", where)
		case m[col] == "":
			return fmt.Errorf("%s.fromSession: column %q has no value name", where, col)
		}
	}
	return nil
}

// validateSessionColumns checks every fromSession of a source and its children.
func (s Source) validateSessionColumns() error {
	if err := validateFromSession("source.columns", s.Columns.FromSession); err != nil {
		return err
	}
	for i, c := range s.Children {
		if err := validateFromSession(fmt.Sprintf("source.children[%d].columns", i), c.Columns.FromSession); err != nil {
			return err
		}
	}
	return nil
}

// SessionValueNames are the names a connection's session lookup produces: its claims, each without
// the app_metadata prefix. An integration with no session lookup produces none.
func (it Integration) SessionValueNames() map[string]bool {
	names := map[string]bool{}
	if it.Connection == nil || it.Connection.Session == nil {
		return names
	}
	for claim := range it.Connection.Session.Claims {
		names[strings.TrimPrefix(claim, SessionClaimPrefix)] = true
	}
	return names
}

// checkSessionValues refuses a fromSession value name the integration's session lookup does not
// produce, in the source and in each child.
func (s Source) checkSessionValues(it Integration) error {
	names := it.SessionValueNames()
	if err := checkValueNames(s.Integration, "source.columns", s.Columns.FromSession, names); err != nil {
		return err
	}
	for i, c := range s.Children {
		if err := checkValueNames(s.Integration, fmt.Sprintf("source.children[%d].columns", i), c.Columns.FromSession, names); err != nil {
			return err
		}
	}
	return nil
}

func checkValueNames(integration, where string, fromSession map[string]string, names map[string]bool) error {
	for _, col := range sortedKeys(fromSession) {
		name := fromSession[col]
		switch {
		case len(names) == 0:
			return fmt.Errorf("%s.fromSession: %q needs a session value but integration %q has no session lookup (connection.session.claims)",
				where, name, integration)
		case !names[name]:
			return fmt.Errorf("%s.fromSession: %q is not produced by connection.session.claims of integration %q (no claim %s%s)",
				where, name, integration, SessionClaimPrefix, name)
		}
	}
	return nil
}

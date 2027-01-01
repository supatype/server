package spec

import (
	"fmt"
	"slices"
	"sort"
)

// Set is the validated view of one manifest. An integration that failed validation is not in it.
type Set struct {
	Integrations map[string]Integration
	Sources      map[string]Source
	Erasure      map[string]Erasure
}

// Error is a problem found while building a Set. Kind is "integration" or "source".
type Error struct {
	Kind string
	Name string
	Err  error
}

func (e *Error) Error() string { return fmt.Sprintf("%s %s: %v", e.Kind, e.Name, e.Err) }

// Unwrap lets errors.Is and errors.As see the cause.
func (e *Error) Unwrap() error { return e.Err }

// FromManifest validates the three manifest maps and returns what is usable, with one error per
// thing left out. An integration with an error is left out; the rest still load. A source whose
// integration is missing or was left out is itself left out. Erasure entries need no cross-check.
func FromManifest(
	integrations map[string]Integration,
	sources map[string]Source,
	erasure map[string]Erasure,
) (*Set, []error) {
	set := &Set{
		Integrations: map[string]Integration{},
		Sources:      map[string]Source{},
		Erasure:      CloneErasures(erasure),
	}
	var errs []error
	for _, name := range sortedKeys(integrations) {
		it := integrations[name]
		if err := it.Validate(name); err != nil {
			errs = append(errs, &Error{Kind: "integration", Name: name, Err: err})
			continue
		}
		set.Integrations[name] = it.Clone().withTenantMatcher()
	}
	for _, table := range sortedKeys(sources) {
		src := sources[table]
		if err := set.checkSource(table, src); err != nil {
			errs = append(errs, &Error{Kind: "source", Name: table, Err: err})
			continue
		}
		set.Sources[table] = src.Clone()
	}
	return set, errs
}

func (s *Set) checkSource(table string, src Source) error {
	if err := src.Validate(table); err != nil {
		return err
	}
	it, ok := s.Integrations[src.Integration]
	if !ok {
		return fmt.Errorf("integration %q is not defined or is not valid", src.Integration)
	}
	return src.checkSessionValues(it)
}

// SourcesFor returns the sources that belong to one integration, by table.
func (s *Set) SourcesFor(integration string) map[string]Source {
	out := map[string]Source{}
	if s == nil {
		return out
	}
	for table, src := range s.Sources {
		if src.Integration == integration {
			out[table] = src
		}
	}
	return out
}

// Topics returns every event topic an integration does something with: those with a handler, those that
// save or remove a source's rows, and those that erase. Sorted, each once.
func (s *Set) Topics(integration string) []string {
	it, _ := s.Integration(integration)
	topics := sortedKeys(it.Erasure)
	if it.Events != nil {
		topics = append(topics, sortedKeys(it.Events.Handlers)...)
	}
	for _, src := range s.SourcesFor(integration) {
		topics = append(append(topics, src.Save...), src.Remove...)
	}
	slices.Sort(topics)
	return slices.Compact(topics)
}

// Integration returns one integration by name.
func (s *Set) Integration(name string) (Integration, bool) {
	if s == nil {
		return Integration{}, false
	}
	it, ok := s.Integrations[name]
	return it, ok
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

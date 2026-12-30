// Package enginekit has what the engines share: writing a row filter as SQL,
// splitting a table into key ranges, running a statement through
// database/sql, cutting a tool's error down. An engine that needs none of it
// has no use for this package, and nothing else imports it.
package enginekit

import (
	"fmt"
	"slices"

	"github.com/jlrickert/siphon/engine"
)

// ReadFacts returns facts as the type its engine gathers. None (a plan made
// without a session) is the zero value; those of another engine are an
// error, as planning without them could lose data.
func ReadFacts[T any](kind engine.Kind, facts engine.Facts) (T, error) {
	var zero T
	switch read := facts.(type) {
	case nil:
		return zero, nil
	case T:
		return read, nil
	}
	return zero, fmt.Errorf("%s: facts of another engine (%T)", kind, facts)
}

// TriggerTables returns the tables and views triggers are on, each once, in
// the order of their first trigger.
func TriggerTables(triggers []engine.Trigger) []engine.Object {
	var tables []engine.Object
	for _, trigger := range triggers {
		if !slices.Contains(tables, trigger.Table) {
			tables = append(tables, trigger.Table)
		}
	}
	return tables
}

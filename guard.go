package siphon

import (
	"slices"
	"strings"

	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
)

// Guard decides whether a move may take the tables its selection came to.
// It is called once, while the move is prepared: after the selection is
// matched against what the source or the backup really holds, and before
// anything is planned, read or written. Its error refuses the move, and is
// what the operation returns, wrapped.
//
// A table is given whenever anything of it moves: its definition, its rows
// or its triggers. Tables a definition only mentions, such as those a view
// reads or a foreign key points at, are not given.
type Guard func(tables []GuardedTable) error

// GuardedTable is a table a move would take.
type GuardedTable struct {
	engine.Object
	// Parents are the tables it is a partition or a child of, however far
	// up: a rule about one of them is about its rows too.
	Parents []engine.Object
}

// checkSource asks g about the tables of a move from a database.
func (g Guard) checkSource(src *source) error {
	if g == nil {
		return nil
	}
	var tables []GuardedTable
	given := map[string]bool{}
	for _, work := range src.spec.Tables {
		given[work.Table.String()] = true
		tables = append(tables, GuardedTable{Object: work.Table.Object, Parents: work.Table.Parents})
	}
	// Triggers can move without their tables (Only).
	for _, table := range triggerTables(src) {
		if !given[table.String()] {
			tables = append(tables, GuardedTable{Object: table.Object, Parents: table.Parents})
		}
	}
	return g(tables)
}

// triggerTables are the tables the chosen triggers of src are on, in the
// inventory's order.
func triggerTables(src *source) []engine.Table {
	on := map[string]bool{}
	for _, trigger := range src.spec.Triggers {
		on[trigger.Table] = true
	}
	return slices.DeleteFunc(slices.Clone(src.inventory.Tables), func(t engine.Table) bool { return !on[t.String()] })
}

// checkUnits asks g about the tables of the units of m a restore loads.
func (g Guard) checkUnits(m *archive.Manifest, units []archive.Unit) error {
	if g == nil {
		return nil
	}
	named := map[string]bool{}
	all := false
	for _, unit := range units {
		switch {
		case unit.Covers.Table != "":
			named[unit.Covers.Table] = true
		case unit.Covers.Kind == engine.CoverAll, unit.Covers.Kind == engine.CoverTriggers:
			// It names no table, so it may hold something of any of them.
			all = true
		}
	}
	var tables []GuardedTable
	for _, table := range m.Tables {
		name := table.String()
		if all || named[name] {
			tables = append(tables, GuardedTable{Object: table, Parents: m.Parents[name]})
		}
		delete(named, name)
	}
	// Triggers backed up without their tables, whose tables the manifest
	// does not list.
	for _, name := range sortedKeys(named) {
		object := engine.Object{Name: name}
		if schema, bare, ok := strings.Cut(name, "."); ok {
			object = engine.Object{Schema: schema, Name: bare}
		}
		tables = append(tables, GuardedTable{Object: object, Parents: m.Parents[name]})
	}
	return g(tables)
}

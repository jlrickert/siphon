package siphon

import (
	"maps"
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
	given := map[engine.Object]bool{}
	for _, work := range src.spec.Tables {
		given[work.Table.Object] = true
		tables = append(tables, GuardedTable{Object: work.Table.Object, Parents: work.Table.Parents})
	}
	// Triggers can move without their tables (Only).
	for _, table := range src.triggerTables() {
		if !given[table.Object] {
			tables = append(tables, GuardedTable{Object: table.Object, Parents: table.Parents})
		}
	}
	return g(tables)
}

// checkUnits asks g about the tables of the units of m a restore loads. When
// it loads only part of the definitions that are together, chosen are the
// tables that part is of.
func (g Guard) checkUnits(m *archive.Manifest, units []archive.Unit, chosen map[engine.Object]bool) error {
	if g == nil {
		return nil
	}
	named := map[engine.Object]bool{}
	all := false
	for _, unit := range units {
		switch {
		case !unit.Covers.Table.IsZero():
			named[unit.Covers.Table] = true
		case unit.Covers.Kind == engine.CoverAll && chosen != nil:
			for table, in := range chosen {
				if in {
					named[table] = true
				}
			}
		case unit.Covers.Kind == engine.CoverAll, unit.Covers.Kind == engine.CoverTriggers:
			// It names no table, so it may hold something of any of them.
			all = true
		}
	}
	var tables []GuardedTable
	for _, table := range m.Tables {
		if all || named[table] {
			tables = append(tables, GuardedTable{Object: table, Parents: m.Parents[table.String()]})
		}
		delete(named, table)
	}
	// Triggers backed up without their tables, whose tables the manifest
	// does not list.
	for _, table := range slices.SortedFunc(maps.Keys(named), compareObjects) {
		tables = append(tables, GuardedTable{Object: table, Parents: m.Parents[table.String()]})
	}
	return g(tables)
}

func compareObjects(a, b engine.Object) int { return strings.Compare(a.String(), b.String()) }

// Package topo orders tables so that each comes after the tables it depends
// on.
package topo

import (
	"errors"
	"sort"
)

// ErrCycle is returned when the dependencies contain a cycle.
var ErrCycle = errors.New("cycle detected in table dependencies")

// TableDependency describes the foreign key dependencies for a single table.
type TableDependency struct {
	Table     string   // table name
	DependsOn []string // tables this table has foreign keys to
}

// TopoSort returns tables in dependency order (dependencies first). Among
// tables that could go in either order, names sort alphabetically, so the
// same dependencies always give the same order. A table that depends on
// itself is no cycle. It returns ErrCycle if the dependencies hold one.
func TopoSort(deps []TableDependency) ([]string, error) {
	dependents := map[string][]string{} // table -> tables that depend on it
	inDegree := map[string]int{}        // table -> number of dependencies
	for _, d := range deps {
		if _, ok := inDegree[d.Table]; !ok {
			inDegree[d.Table] = 0
		}
		for _, dep := range d.DependsOn {
			if _, ok := inDegree[dep]; !ok {
				inDegree[dep] = 0
			}
		}
	}
	for _, d := range deps {
		seen := map[string]bool{}
		for _, dep := range d.DependsOn {
			if dep == d.Table || seen[dep] {
				continue
			}
			seen[dep] = true
			dependents[dep] = append(dependents[dep], d.Table)
			inDegree[d.Table]++
		}
	}

	// Kahn's algorithm, always taking the first ready name.
	var ready []string
	for table, degree := range inDegree {
		if degree == 0 {
			ready = append(ready, table)
		}
	}
	sort.Strings(ready)
	result := make([]string, 0, len(inDegree))
	for len(ready) > 0 {
		table := ready[0]
		ready = ready[1:]
		result = append(result, table)
		added := false
		for _, dependent := range dependents[table] {
			inDegree[dependent]--
			if inDegree[dependent] == 0 {
				ready = append(ready, dependent)
				added = true
			}
		}
		if added {
			sort.Strings(ready)
		}
	}
	if len(result) != len(inDegree) {
		return nil, ErrCycle
	}
	return result, nil
}

package siphon

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"filippo.io/age"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
)

// restoreUnits returns the units of m that sel keeps, in the order they
// are restored, and what choosing them had to say.
func restoreUnits(m *archive.Manifest, sel Selection) ([]archive.Unit, []engine.Notice, error) {
	if err := checkSelection(sel, engine.ContentAll, Rows{}); err != nil {
		return nil, nil, err
	}
	if wholeSelection(sel) {
		return m.Units, nil, nil
	}
	if m.WholeOnly() {
		return nil, nil, fmt.Errorf("%w: the backup is one snapshot, as %s dumps it", ErrRestoreWhole, m.Engine)
	}
	var keep func(engine.Coverage) bool
	var exclude []string
	var err error
	switch s := sel.(type) {
	case Objects:
		exclude = s.Exclude
		keep, err = keepObjects(s, m)
	case Only:
		if hasDefinitions(m.Units) {
			return nil, nil, fmt.Errorf("%w or by table: the backup keeps its definitions together, as %s dumps them", ErrRestoreWhole, m.Engine)
		}
		exclude = s.Exclude
		keep, err = keepOnly(s)
	default:
		err = fmt.Errorf("%w: a restore cannot take a selection %T", ErrInvalidRequest, sel)
	}
	if err != nil {
		return nil, nil, err
	}
	units := slices.DeleteFunc(slices.Clone(m.Units), func(u archive.Unit) bool { return !keep(u.Covers) })
	if len(units) == 0 {
		return nil, nil, fmt.Errorf("%w: nothing in the backup matches the selection", ErrNoSuchObject)
	}
	// The names a unit is known by: a view's only when it has triggers.
	named := slices.Clone(m.Tables)
	for _, unit := range m.Units {
		if !unit.Covers.Table.IsZero() {
			named = append(named, unit.Covers.Table)
		}
	}
	if hasDefinitions(units) {
		return units, nil, nil // the views are not known until they are divided
	}
	return units, excludesNothing(exclude, named), nil
}

// hasDefinitions reports whether the definitions of everything are together
// in some of units (engine.CoverAll).
func hasDefinitions(units []archive.Unit) bool {
	return slices.ContainsFunc(units, func(u archive.Unit) bool { return u.Covers.Kind == engine.CoverAll })
}

// chooseTables says which of a backup's tables s takes. As when they are
// read from a database, one that is part of another goes with it.
func chooseTables(s Objects, m *archive.Manifest) (map[engine.Object]bool, error) {
	include, _ := compilePatterns(s.Tables)
	exclude, _ := compilePatterns(s.Exclude)
	choose := chooser(include, exclude)
	chosen := map[engine.Object]bool{}
	for _, table := range m.Tables {
		chosen[table] = choose(table, m.Parents[table.String()]...)
	}
	for _, pattern := range include {
		if !pattern.used {
			return nil, fmt.Errorf("%w: the backup has no table matching %s", ErrNoSuchObject, pattern.pattern)
		}
	}
	return chosen, nil
}

// keepObjects says which units s keeps of a backup.
func keepObjects(s Objects, m *archive.Manifest) (func(engine.Coverage) bool, error) {
	chosen, err := chooseTables(s, m)
	if err != nil {
		return nil, err
	}
	exclude, _ := compilePatterns(s.Exclude)
	scoped := len(s.Tables) > 0
	some := !scoped || s.Views == IncludeYes || s.Routines == IncludeYes || slices.Contains(slices.Collect(maps.Values(chosen)), true)
	// What belongs to no one table goes when tables are named, unless asked
	// for.
	whole := func(inc Include) bool { return inc == IncludeYes || (inc == IncludeAuto && !scoped) }
	return func(covers engine.Coverage) bool {
		switch covers.Kind {
		case engine.CoverTable:
			return chosen[covers.Table]
		case engine.CoverTriggers:
			if s.Triggers == IncludeNo || covers.Table.IsZero() {
				return whole(s.Triggers)
			}
			if in, isTable := chosen[covers.Table]; isTable {
				return in
			}
			// On a view, whose triggers follow it, or on a table the backup
			// does not hold.
			return whole(s.Views) && !matchAny(exclude, covers.Table)
		case engine.CoverViews:
			return whole(s.Views)
		case engine.CoverRoutines:
			return whole(s.Routines)
		case engine.CoverEvents:
			return whole(s.Events)
		case engine.CoverAll:
			return some // of it, which divide chooses
		}
		return false
	}, nil
}

// dividedTables are the tables that sel takes of a backup whose definitions
// units have together, and nil when those are loaded whole.
func dividedTables(m *archive.Manifest, units []archive.Unit, sel Selection) (map[engine.Object]bool, error) {
	s, ok := sel.(Objects)
	if !ok || wholeSelection(sel) || !hasDefinitions(units) {
		return nil, nil
	}
	return chooseTables(s, m)
}

// divide takes the definitions apart that units have together, to load only
// those of the tables chosen and what else s takes. It returns the content of
// each such unit, by its index in units.
func (c *Client) divide(dir string, m *archive.Manifest, identities []age.Identity, units []archive.Unit, chosen map[engine.Object]bool, s Objects, e engine.Engine) (map[int][]byte, []engine.Notice, error) {
	divider, ok := e.Planner().(engine.Divider)
	if !ok {
		return nil, nil, fmt.Errorf("%w: it keeps the definitions of all it holds together, as %s dumps them", ErrRestoreWhole, m.Engine)
	}
	include, _ := compilePatterns(s.Tables)
	exclude, _ := compilePatterns(s.Exclude)
	choose := chooser(include, exclude)
	scoped := len(include) > 0
	named := slices.Clone(m.Tables)
	part := engine.Part{
		Scoped: scoped, Triggers: s.Triggers != IncludeNo,
		Routines: s.Routines == IncludeYes || (s.Routines == IncludeAuto && !scoped),
		View: func(view engine.Object) bool {
			named = append(named, view)
			return s.Views == IncludeYes && !matchAny(exclude, view) || s.Views == IncludeAuto && choose(view)
		},
	}
	for _, table := range m.Tables {
		if chosen[table] {
			part.Tables = append(part.Tables, table)
		} else {
			part.LeftOut = append(part.LeftOut, table)
		}
	}
	var definitions []engine.Definitions
	var indexes []int
	for i, unit := range units {
		if unit.Covers.Kind != engine.CoverAll {
			continue
		}
		sql, err := readUnit(c.rt, dir, m, unit, identities, maxHeld)
		if err != nil {
			return nil, nil, err
		}
		definitions, indexes = append(definitions, engine.Definitions{Phase: unit.Phase, SQL: sql}), append(indexes, i)
	}
	division, err := divider.Divide(part, definitions)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrRestoreWhole, err)
	}
	out := map[int][]byte{}
	for i, at := range indexes {
		out[at] = division.SQL[i]
	}
	return out, append(division.Notices, excludesNothing(s.Exclude, named)...), nil
}

// maxHeld bounds the definitions a restore of part of a backup holds in memory
// to divide them. A few bytes of somebody else's backup can unpack to any
// length.
const maxHeld = 256 << 20

func readUnit(rt *toolkit.Runtime, dir string, m *archive.Manifest, unit archive.Unit, identities []age.Identity, most int64) ([]byte, error) {
	reader, err := archive.OpenUnit(rt, dir, m, unit, identities...)
	if err != nil {
		return nil, err
	}
	sql, err := io.ReadAll(io.LimitReader(reader, most+1))
	if err == nil && int64(len(sql)) > most {
		err = fmt.Errorf("%w: its definitions in %s are longer than %d bytes", ErrRestoreWhole, unit.File, most)
	}
	return sql, errors.Join(err, reader.Close())
}

// keepOnly says which units s keeps.
func keepOnly(s Only) (func(engine.Coverage) bool, error) {
	kinds := map[engine.CoverKind]bool{}
	for _, kind := range s.Kinds {
		kinds[coverKind(kind)] = true
	}
	if kinds[engine.CoverViews] && len(s.Exclude) > 0 {
		return nil, fmt.Errorf("%w: a backup keeps its views together, so they are restored together, and none can be excluded", ErrInvalidRequest)
	}
	exclude, _ := compilePatterns(s.Exclude)
	return func(covers engine.Coverage) bool {
		return kinds[covers.Kind] && (covers.Kind != engine.CoverTriggers || !matchAny(exclude, covers.Table))
	}, nil
}

// wholeSelection reports whether sel takes all there is.
func wholeSelection(sel Selection) bool {
	switch s := sel.(type) {
	case nil:
		return true
	case Objects:
		return len(s.Tables) == 0 && len(s.Exclude) == 0 &&
			s.Views != IncludeNo && s.Routines != IncludeNo && s.Events != IncludeNo && s.Triggers != IncludeNo
	}
	return false
}

// coverKind is the coverage of the units that hold a kind Only takes.
func coverKind(kind ObjectKind) engine.CoverKind {
	switch kind {
	case KindViews:
		return engine.CoverViews
	case KindRoutines:
		return engine.CoverRoutines
	case KindEvents:
		return engine.CoverEvents
	case KindTriggers:
		return engine.CoverTriggers
	}
	return ""
}

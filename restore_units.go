package siphon

import (
	"fmt"
	"slices"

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
		what := "keeps what it holds in a unit that belongs to all of it"
		if m.Snapshot {
			what = "is one snapshot"
		}
		return nil, nil, fmt.Errorf("%w: the backup %s, as %s dumps it", ErrRestoreWhole, what, m.Engine)
	}
	var keep func(engine.Coverage) bool
	var exclude []string
	var err error
	switch s := sel.(type) {
	case Objects:
		exclude = s.Exclude
		keep, err = keepObjects(s, m.Tables)
	case Only:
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
	return units, excludesNothing(exclude, named), nil
}

// keepObjects says which units s keeps of a backup that holds tables.
func keepObjects(s Objects, tables []engine.Object) (func(engine.Coverage) bool, error) {
	include, _ := compilePatterns(s.Tables)
	exclude, _ := compilePatterns(s.Exclude)
	scoped := len(include) > 0
	chosen := map[engine.Object]bool{}
	for _, table := range tables {
		// Evaluate both, so every pattern that matches is marked used.
		in := matchAny(include, table) || !scoped
		out := matchAny(exclude, table)
		chosen[table] = in && !out
	}
	for _, pattern := range include {
		if !pattern.used {
			return nil, fmt.Errorf("%w: the backup has no table matching %s", ErrNoSuchObject, pattern.pattern)
		}
	}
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
		}
		return false
	}, nil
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

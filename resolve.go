package siphon

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jlrickert/siphon/engine"
)

// resolveSpec turns a selection and row options into the objects of a
// Spec, against what the source holds. caps are the source engine's.
func resolveSpec(inv *engine.Inventory, sel Selection, rows Rows, content engine.Content, caps engine.Caps) (engine.Spec, []engine.Notice, error) {
	spec := engine.Spec{Content: content}
	if err := checkSelection(sel, content, rows); err != nil {
		return spec, nil, err
	}
	switch s := sel.(type) {
	case Only:
		notices, err := resolveOnly(&spec, inv, s, caps)
		return spec, append(excludesNothing(s.Exclude, tablesAndViews(inv)), notices...), err
	case exactly:
		resolveExactly(&spec, inv, s, caps)
		return spec, nil, nil
	}
	objects, _ := sel.(Objects)
	include, _ := compilePatterns(objects.Tables)
	exclude, _ := compilePatterns(objects.Exclude)
	scoped := len(include) > 0
	chosen := chooser(include, exclude)

	selected := map[engine.Object]bool{}
	for _, table := range inv.Tables {
		if chosen(table.Object, table.Parents...) {
			spec.Tables = append(spec.Tables, engine.TableWork{Table: table})
			selected[table.Object] = true
		}
	}
	// Definitions other than tables only move with structure.
	var wanted []engine.CoverKind
	if content.Structure() {
		for _, view := range inv.Views {
			switch {
			case objects.Views == IncludeNo:
			case objects.Views == IncludeYes && !matchAny(exclude, view):
				spec.Views = append(spec.Views, view)
			case objects.Views == IncludeAuto && chosen(view):
				spec.Views = append(spec.Views, view)
			}
		}
		if objects.Triggers != IncludeNo {
			wanted = append(wanted, engine.CoverTriggers)
			// A trigger may be on a view (INSTEAD OF), and follows it too.
			on := maps.Clone(selected)
			for _, view := range spec.Views {
				on[view] = true
			}
			for _, trigger := range inv.Triggers {
				if on[trigger.Table] {
					spec.Triggers = append(spec.Triggers, trigger)
				}
			}
		}
		if objects.Routines == IncludeYes || (objects.Routines == IncludeAuto && !scoped) {
			wanted = append(wanted, engine.CoverRoutines)
			spec.Routines = inv.Routines
			spec.Others = caps.Others
		}
		if objects.Events == IncludeYes || (objects.Events == IncludeAuto && !scoped) {
			wanted = append(wanted, engine.CoverEvents)
			spec.Events = inv.Events
		}
	}
	for _, m := range include {
		if !m.used {
			if m.literal {
				return spec, nil, fmt.Errorf("%w: the source has no table or view named %q", ErrNoSuchObject, m.pattern)
			}
			return spec, nil, fmt.Errorf("%w: pattern %s matches nothing in the source", ErrNoSuchObject, m.pattern)
		}
	}
	notices, err := resolveRows(&spec, rows)
	notices = append(excludesNothing(objects.Exclude, tablesAndViews(inv)), notices...)
	return spec, append(notices, unseen(inv, wanted...)...), err
}

// unseen says which of the kinds wanted the user may not see all of.
func unseen(inv *engine.Inventory, wanted ...engine.CoverKind) []engine.Notice {
	var notices []engine.Notice
	for _, u := range inv.Unseen {
		if slices.Contains(wanted, u.Kind) {
			notices = append(notices, engine.Notice{Code: NoticeUnseen, Subject: string(u.Kind), Text: fmt.Sprintf(
				"the source does not show this login all of its %s, so some may be missing from what is taken; on that server, run: %s", u.Kind, u.Grant)})
		}
	}
	return notices
}

// resolveOnly fills spec for a selection that takes kinds of object and no
// tables. The notices say of which the source may not have shown every one.
func resolveOnly(spec *engine.Spec, inv *engine.Inventory, only Only, caps engine.Caps) ([]engine.Notice, error) {
	kinds := map[ObjectKind]bool{}
	wanted := make([]engine.CoverKind, 0, len(only.Kinds))
	for _, kind := range only.Kinds {
		kinds[kind] = true
		wanted = append(wanted, engine.CoverKind(kind))
	}
	exclude, _ := compilePatterns(only.Exclude)
	if kinds[KindViews] {
		for _, view := range inv.Views {
			if !matchAny(exclude, view) {
				spec.Views = append(spec.Views, view)
			}
		}
	}
	if kinds[KindTriggers] {
		out := map[engine.Object]bool{}
		for _, table := range inv.Tables {
			out[table.Object] = slices.ContainsFunc(table.Parents, func(parent engine.Object) bool { return matchAny(exclude, parent) })
		}
		for _, trigger := range inv.Triggers {
			if !matchAny(exclude, trigger.Table) && !out[trigger.Table] {
				spec.Triggers = append(spec.Triggers, trigger)
			}
		}
	}
	if kinds[KindRoutines] {
		spec.Routines = inv.Routines
		spec.Others = caps.Others
	}
	if kinds[KindEvents] {
		spec.Events = inv.Events
	}
	notices := unseen(inv, wanted...)
	if len(spec.Views)+len(spec.Triggers)+len(spec.Routines)+len(spec.Events) == 0 && !spec.Others {
		names := make([]string, len(only.Kinds))
		for i, kind := range only.Kinds {
			names[i] = string(kind)
		}
		err := fmt.Errorf("%w: the source has none of: %s", ErrNoSuchObject, strings.Join(names, ", "))
		for _, notice := range notices {
			err = fmt.Errorf("%w; %s", err, notice.Text)
		}
		return nil, err
	}
	return notices, nil
}

// resolveRows gives each table of spec the filter rows amount to for it. The
// notices say where a filter could not do what was asked.
func resolveRows(spec *engine.Spec, rows Rows) ([]engine.Notice, error) {
	if rows.IsZero() {
		return nil, nil
	}
	selected := map[string]bool{}
	for _, work := range spec.Tables {
		selected[work.Table.String()] = true
	}
	for _, perTable := range []struct {
		what   string
		tables []string
	}{{"a condition", sortedKeys(rows.Where)}, {"a time column", sortedKeys(rows.TimeColumns)},
		{"a row limit", sortedKeys(rows.Limits)}, {"a time window", sortedKeys(rows.Windows)}} {
		for _, name := range perTable.tables {
			if !selected[name] {
				return nil, fmt.Errorf("%w: %s is given for %q, which is not a selected table", ErrInvalidRequest, perTable.what, name)
			}
		}
	}

	var filtered, whole, unordered []string
	for i := range spec.Tables {
		work := &spec.Tables[i]
		table := work.Table
		name := table.String()
		where, _ := ofTable(rows.Where, table)
		filter := engine.RowFilter{Where: where, Limit: rows.Limit}
		if limit, own := ofTable(rows.Limits, table); own {
			filter.Limit = limit
		}
		window, ownWindow := ofTable(rows.Windows, table)
		if !ownWindow {
			window = rows.window()
		}

		if column, explicit := ofTable(rows.TimeColumns, table); explicit {
			if _, ok := table.Column(column); !ok {
				return nil, fmt.Errorf("%w: table %s has no column %q to use as its time column", ErrInvalidRequest, name, column)
			}
			filter.TimeColumn = column
		} else if _, ok := table.Column(rows.TimeColumn); ok && rows.TimeColumn != "" {
			filter.TimeColumn = rows.TimeColumn
		}
		switch {
		case window.IsZero():
		case filter.TimeColumn != "":
			filter.Since, filter.Until = window.Since, window.Until
		case ownWindow:
			return nil, fmt.Errorf("%w: a time window is given for table %s, which has no time column", ErrInvalidRequest, name)
		default:
			whole = append(whole, name)
		}
		if filter.Limit > 0 && filter.TimeColumn == "" && len(table.PrimaryKey) == 0 {
			unordered = append(unordered, name)
		}
		// A time column with nothing to apply it to filters nothing.
		if filter.Where == "" && filter.Limit == 0 && filter.Since.IsZero() && filter.Until.IsZero() {
			continue
		}
		work.Filter = filter
		filtered = append(filtered, name)
	}

	var notices []engine.Notice
	slices.Sort(whole)
	if len(whole) > 0 {
		notices = append(notices, engine.Notice{Code: NoticeNoTimeColumn, Subject: strings.Join(whole, ", "),
			Text: "no time column, so every row is taken from: " + strings.Join(whole, ", ")})
	}
	if len(unordered) > 0 {
		notices = append(notices, engine.Notice{Code: NoticeLimitUnordered, Subject: strings.Join(unordered, ", "),
			Text: "no primary key or time column, so which rows the limit keeps is arbitrary for: " + strings.Join(unordered, ", ")})
	}
	if len(filtered) > 0 {
		notices = append(notices, engine.Notice{Code: NoticeRowsFiltered, Subject: strings.Join(filtered, ", "),
			Text: "rows are filtered, so foreign keys may point at rows that were not taken, in: " + strings.Join(filtered, ", ")})
	}
	return notices, nil
}

// ofTable is what a map gives for a table by its name or, as a table's rows
// are held by its partitions and children, else for one it is part of.
func ofTable[T any](given map[string]T, table engine.Table) (T, bool) {
	value, ok := given[table.String()]
	for _, parent := range table.Parents {
		if ok {
			break
		}
		value, ok = given[parent.String()]
	}
	return value, ok
}

// exactly is a selection of particular objects, made inside the library for a
// recovery backup. No caller can give one.
type exactly struct {
	tables, views map[engine.Object]bool
	// triggers are taken besides those of the tables and views.
	triggers         map[engine.Trigger]bool
	routines, events bool
}

func (exactly) selection() {}

func (e exactly) empty() bool {
	return len(e.tables)+len(e.views)+len(e.triggers) == 0 && !e.routines && !e.events
}

func (e exactly) equal(o exactly) bool {
	return maps.Equal(e.tables, o.tables) && maps.Equal(e.views, o.views) && maps.Equal(e.triggers, o.triggers) &&
		e.routines == o.routines && e.events == o.events
}

// resolveExactly fills spec with what e names of inv.
func resolveExactly(spec *engine.Spec, inv *engine.Inventory, e exactly, caps engine.Caps) {
	for _, table := range inv.Tables {
		if e.tables[table.Object] {
			spec.Tables = append(spec.Tables, engine.TableWork{Table: table})
		}
	}
	for _, view := range inv.Views {
		if e.views[view] {
			spec.Views = append(spec.Views, view)
		}
	}
	for _, trigger := range inv.Triggers {
		if e.tables[trigger.Table] || e.views[trigger.Table] || e.triggers[trigger] {
			spec.Triggers = append(spec.Triggers, trigger)
		}
	}
	if e.routines {
		spec.Routines, spec.Others = inv.Routines, caps.Others
	}
	if e.events {
		spec.Events = inv.Events
	}
}

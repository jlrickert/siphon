package siphon

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jlrickert/siphon/engine"
)

// Selection chooses the objects of a database an operation takes:
// [Objects] or [Only]. Nil is the whole database.
type Selection interface{ selection() }

// Objects chooses tables by pattern, and what goes with them. The zero
// value is the whole database.
//
// A pattern is an object's name, a glob (orders_*), or a regular expression
// between slashes (/^log_/). A table outside the engine's default schema is
// named with its schema (audit.log); a bare name matches in every schema.
//
// Naming tables scopes the selection: views are then included only when a
// pattern matches them, and routines and events only when asked for.
// Triggers follow their tables, and views. Whatever else an engine keeps in a database
// (Caps.Others) goes with the routines.
type Objects struct {
	Tables  []string
	Exclude []string

	Views    Include
	Routines Include
	Events   Include
	Triggers Include
}

func (Objects) selection() {}

// Only takes some kinds of object and no tables. It is how views and
// routines are moved in steps of their own. Exclude still leaves out views
// by name, and the triggers of tables by the table's name.
type Only struct {
	Kinds   []ObjectKind
	Exclude []string
}

func (Only) selection() {}

// ObjectKind is a kind of object Only can take.
type ObjectKind string

// The kinds Only can take.
const (
	KindViews    ObjectKind = "views"
	KindRoutines ObjectKind = "routines"
	KindEvents   ObjectKind = "events"
	KindTriggers ObjectKind = "triggers"
)

// Include says whether a kind of object takes part.
type Include int

const (
	// IncludeAuto leaves it to the selection: see Objects.
	IncludeAuto Include = iota
	// IncludeYes takes every object of the kind (views: every view not
	// excluded).
	IncludeYes
	// IncludeNo takes none.
	IncludeNo
)

// Rows narrows the rows taken from the selected tables. The zero value
// takes every row.
type Rows struct {
	// Limit keeps at most this many rows of each table, the newest: by the
	// table's time column when it has one, otherwise by primary key.
	Limit int
	// Limits is the limit of particular tables, by name, in place of Limit;
	// 0 keeps every row.
	Limits map[string]int
	// Since and Until keep rows whose time column is in [Since, Until). A
	// zero time leaves that side open.
	Since time.Time
	Until time.Time
	// Windows is the time window of particular tables, by name, in place of
	// Since and Until; the zero Window is all of time. A table given a
	// window must have a time column.
	Windows map[string]Window
	// TimeColumn is the time column of every table that has a column of
	// that name; TimeColumns names it for particular tables. A table with
	// no time column is taken whole, and a notice says so.
	TimeColumn  string
	TimeColumns map[string]string
	// Where is a raw SQL condition for particular tables, by name.
	Where map[string]string
}

// Window is a span of time, [Since, Until). A zero time leaves that side
// open.
type Window struct{ Since, Until time.Time }

// IsZero reports whether w is all of time.
func (w Window) IsZero() bool { return w.Since.IsZero() && w.Until.IsZero() }

func (w Window) check() error {
	if !w.Since.IsZero() && !w.Until.IsZero() && !w.Until.After(w.Since) {
		return fmt.Errorf("%w: until (%s) is not after since (%s)", ErrInvalidRequest,
			w.Until.Format(time.RFC3339), w.Since.Format(time.RFC3339))
	}
	return nil
}

// IsZero reports whether r says nothing, and so takes every row.
func (r Rows) IsZero() bool {
	return r.Limit == 0 && r.window().IsZero() && r.TimeColumn == "" &&
		len(r.Limits)+len(r.Windows)+len(r.TimeColumns)+len(r.Where) == 0
}

// window is the window of the tables Windows does not name.
func (r Rows) window() Window { return Window{Since: r.Since, Until: r.Until} }

// check refuses rows that say something impossible, before anything
// connects.
func (r Rows) check() error {
	if r.Limit < 0 {
		return fmt.Errorf("%w: a row limit must not be negative", ErrInvalidRequest)
	}
	for _, table := range sortedKeys(r.Limits) {
		if r.Limits[table] < 0 {
			return fmt.Errorf("%w: the row limit of %s must not be negative", ErrInvalidRequest, table)
		}
	}
	if err := r.window().check(); err != nil {
		return err
	}
	for _, table := range sortedKeys(r.Windows) {
		if err := r.Windows[table].check(); err != nil {
			return fmt.Errorf("table %s: %w", table, err)
		}
	}
	if !r.window().IsZero() && r.TimeColumn == "" && len(r.TimeColumns) == 0 {
		return fmt.Errorf("%w: a time window needs a time column", ErrInvalidRequest)
	}
	return nil
}

// The codes of the notices a selection gives.
const (
	NoticeRowsFiltered   = "rows-filtered"
	NoticeNoTimeColumn   = "no-time-column"
	NoticeLimitUnordered = "limit-unordered"
)

// matcher is one compiled pattern.
type matcher struct {
	pattern string
	literal bool
	match   func(name string) bool
	used    bool
}

// matches reports whether the pattern matches the object, by its bare or
// its schema-qualified name.
func (m *matcher) matches(object engine.Object) bool {
	return m.match(object.Name) || (object.Schema != "" && m.match(object.String()))
}

// Patterns are compiled table patterns, as Objects takes them.
type Patterns struct{ matchers []*matcher }

// CompilePatterns compiles patterns. One that cannot be is
// ErrInvalidRequest.
func CompilePatterns(patterns []string) (Patterns, error) {
	matchers, err := compilePatterns(patterns)
	return Patterns{matchers: matchers}, err
}

// Match returns the first pattern that matches the object, by its bare or
// its schema-qualified name, as a selection matches it.
func (p Patterns) Match(object engine.Object) (pattern string, ok bool) {
	for _, m := range p.matchers {
		if m.matches(object) {
			return m.pattern, true
		}
	}
	return "", false
}

func compilePatterns(patterns []string) ([]*matcher, error) {
	matchers := make([]*matcher, 0, len(patterns))
	for _, pattern := range patterns {
		m := &matcher{pattern: pattern}
		switch {
		case len(pattern) > 2 && strings.HasPrefix(pattern, "/") && strings.HasSuffix(pattern, "/"):
			re, err := regexp.Compile(pattern[1 : len(pattern)-1])
			if err != nil {
				return nil, fmt.Errorf("%w: pattern %s: %w", ErrInvalidRequest, pattern, err)
			}
			m.match = re.MatchString
		case strings.ContainsAny(pattern, "*?["):
			if _, err := path.Match(pattern, ""); err != nil {
				return nil, fmt.Errorf("%w: pattern %s: %w", ErrInvalidRequest, pattern, err)
			}
			m.match = func(name string) bool {
				ok, _ := path.Match(pattern, name)
				return ok
			}
		case pattern == "":
			return nil, fmt.Errorf("%w: an empty table pattern", ErrInvalidRequest)
		default:
			m.literal = true
			m.match = func(name string) bool { return name == pattern }
		}
		matchers = append(matchers, m)
	}
	return matchers, nil
}

// matchAny reports whether any pattern matches the object, by its bare or
// its schema-qualified name, and marks every one that does as used.
func matchAny(matchers []*matcher, object engine.Object) bool {
	matched := false
	for _, m := range matchers {
		if m.matches(object) {
			m.used = true
			matched = true
		}
	}
	return matched
}

// checkSelection refuses a selection that says something impossible for
// content, before anything connects.
func checkSelection(sel Selection, content engine.Content, rows Rows) error {
	switch s := sel.(type) {
	case nil:
	case Objects:
		if !content.Structure() && (s.Views == IncludeYes || s.Routines == IncludeYes || s.Events == IncludeYes || s.Triggers == IncludeYes) {
			return fmt.Errorf("%w: only rows move, so views, routines, events and triggers cannot be included", ErrInvalidRequest)
		}
		for _, patterns := range [][]string{s.Tables, s.Exclude} {
			if _, err := compilePatterns(patterns); err != nil {
				return err
			}
		}
	case Only:
		if len(s.Kinds) == 0 {
			return fmt.Errorf("%w: only names no kind of object", ErrInvalidRequest)
		}
		for _, kind := range s.Kinds {
			switch kind {
			case KindViews, KindRoutines, KindEvents, KindTriggers:
			default:
				return fmt.Errorf("%w: only: unknown kind %q (views, routines, events, triggers)", ErrInvalidRequest, kind)
			}
		}
		if !content.Structure() {
			return fmt.Errorf("%w: only takes definitions, and only rows move", ErrInvalidRequest)
		}
		if !rows.IsZero() {
			return fmt.Errorf("%w: row filters apply to tables, and only takes none", ErrInvalidRequest)
		}
		if _, err := compilePatterns(s.Exclude); err != nil {
			return err
		}
	case exactly:
	default:
		return fmt.Errorf("%w: unknown selection %T", ErrInvalidRequest, sel)
	}
	if !rows.IsZero() && !content.Data() {
		return fmt.Errorf("%w: row filters apply to rows, and none move", ErrInvalidRequest)
	}
	return rows.check()
}

// resolveSpec turns a selection and row options into the objects of a
// Spec, against what the source holds. caps are the source engine's.
func resolveSpec(inv *engine.Inventory, sel Selection, rows Rows, content engine.Content, caps engine.Caps) (engine.Spec, []engine.Notice, error) {
	spec := engine.Spec{Content: content}
	if err := checkSelection(sel, content, rows); err != nil {
		return spec, nil, err
	}
	switch s := sel.(type) {
	case Only:
		return spec, nil, resolveOnly(&spec, inv, s, caps)
	case exactly:
		resolveExactly(&spec, inv, s, caps)
		return spec, nil, nil
	}
	objects, _ := sel.(Objects)
	include, _ := compilePatterns(objects.Tables)
	exclude, _ := compilePatterns(objects.Exclude)
	scoped := len(include) > 0
	chosen := func(object engine.Object) bool {
		// Evaluate both, so every pattern that matches is marked used.
		in := matchAny(include, object) || !scoped
		out := matchAny(exclude, object)
		return in && !out
	}

	selected := map[string]bool{}
	for _, table := range inv.Tables {
		if chosen(table.Object) {
			spec.Tables = append(spec.Tables, engine.TableWork{Table: table})
			selected[table.String()] = true
		}
	}
	// Definitions other than tables only move with structure.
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
			// A trigger may be on a view (INSTEAD OF), and follows it too.
			on := maps.Clone(selected)
			for _, view := range spec.Views {
				on[view.String()] = true
			}
			for _, trigger := range inv.Triggers {
				if on[trigger.Table] {
					spec.Triggers = append(spec.Triggers, trigger)
				}
			}
		}
		if objects.Routines == IncludeYes || (objects.Routines == IncludeAuto && !scoped) {
			spec.Routines = inv.Routines
			spec.Others = caps.Others
		}
		if objects.Events == IncludeYes || (objects.Events == IncludeAuto && !scoped) {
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
	notices, err := resolveRows(&spec, rows, selected)
	return spec, notices, err
}

// resolveOnly fills spec for a selection that takes kinds of object and no
// tables.
func resolveOnly(spec *engine.Spec, inv *engine.Inventory, only Only, caps engine.Caps) error {
	kinds := map[ObjectKind]bool{}
	for _, kind := range only.Kinds {
		kinds[kind] = true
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
		for _, trigger := range inv.Triggers {
			if !matchAny(exclude, engine.Object{Name: trigger.Table}) {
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
	if len(spec.Views)+len(spec.Triggers)+len(spec.Routines)+len(spec.Events) == 0 && !spec.Others {
		names := make([]string, len(only.Kinds))
		for i, kind := range only.Kinds {
			names[i] = string(kind)
		}
		return fmt.Errorf("%w: the source has none of: %s", ErrNoSuchObject, strings.Join(names, ", "))
	}
	return nil
}

// resolveRows gives each table of spec the filter rows amount to for it.
// selected are the tables of the spec, by name. The notices say where a
// filter could not do what was asked.
func resolveRows(spec *engine.Spec, rows Rows, selected map[string]bool) ([]engine.Notice, error) {
	if rows.IsZero() {
		return nil, nil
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
		filter := engine.RowFilter{Where: rows.Where[name], Limit: rows.Limit}
		if limit, own := rows.Limits[name]; own {
			filter.Limit = limit
		}
		window, ownWindow := rows.Windows[name]
		if !ownWindow {
			window = rows.window()
		}

		if column, explicit := rows.TimeColumns[name]; explicit {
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
	sort.Strings(whole)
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

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

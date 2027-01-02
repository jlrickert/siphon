package siphon

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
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
// Triggers follow their tables and views. Whatever else an engine keeps in a
// database (Caps.Others) goes with the routines.
//
// A table comes with its partitions and the tables that inherit from it,
// unless Exclude names them. One of those left out of a table that is
// replaced is ErrPartLeftOut where the destination has it: it would go
// with the table.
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
//
// What the maps give for a table goes for its partitions and children too,
// which hold its rows, unless they name those themselves: a limit is of each
// of them.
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
	// NoticeExcludesNothing: a pattern to exclude matches nothing, so what
	// it was meant to leave out may be taken.
	NoticeExcludesNothing = "excludes-nothing"
	// NoticeUnseen: the user may not see every routine, trigger or event of
	// the source, which says nothing of those it leaves out.
	NoticeUnseen = "unseen"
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

// chooser says whether a selection of these patterns takes an object. A
// table's rows are also those of its partitions and children (parents is
// empty for what has none), so they come with it and stay out with it. One
// that is itself included comes even when what it is part of is excluded.
func chooser(include, exclude []*matcher) func(object engine.Object, parents ...engine.Object) bool {
	return func(object engine.Object, parents ...engine.Object) bool {
		// Evaluate everything, so every pattern that matches is marked used.
		in, out := matchAny(include, object), matchAny(exclude, object)
		for _, parent := range parents {
			out = matchAny(exclude, parent) && !matchAny(include, object) || out
		}
		in = in || len(include) == 0
		for _, parent := range parents {
			in = matchAny(include, parent) || in
		}
		return in && !out
	}
}

// excludesNothing gives a notice for each pattern of a selection's Exclude
// that matches none of objects. The patterns compile.
func excludesNothing(patterns []string, objects []engine.Object) []engine.Notice {
	var notices []engine.Notice
	matchers, _ := compilePatterns(patterns)
	for _, m := range matchers {
		if !slices.ContainsFunc(objects, m.matches) {
			notices = append(notices, engine.Notice{Code: NoticeExcludesNothing, Subject: m.pattern,
				Text: fmt.Sprintf("%s is to be left out, and matches no table or view", m.pattern)})
		}
	}
	return notices
}

// tablesAndViews names the tables and views of an inventory.
func tablesAndViews(inv *engine.Inventory) []engine.Object {
	objects := slices.Clone(inv.Views)
	for _, table := range inv.Tables {
		objects = append(objects, table.Object)
	}
	return objects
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

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

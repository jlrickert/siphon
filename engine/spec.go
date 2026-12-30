package engine

import "time"

// Spec is a move, resolved: the objects chosen from the source's inventory,
// what of them moves, and how the source is read. The library builds it from
// a request; a planner turns it into steps.
type Spec struct {
	Content Content
	// Read is how the source is read. Nil is PerTable{}.
	Read Read

	Tables   []TableWork
	Views    []Object
	Triggers []Trigger
	Routines []Routine
	Events   []Object
	// Others moves with routines what the engine keeps besides tables,
	// views, triggers, routines and events (Caps.Others).
	Others bool

	// KeepDefiner keeps definers and owners as they are. Without it they are
	// stripped, so objects belong to whoever loads them.
	KeepDefiner bool
}

// Content is what of the chosen objects moves.
type Content int

const (
	// ContentAll moves definitions and rows, replacing what the destination
	// has of the same name.
	ContentAll Content = iota
	// ContentStructure moves definitions only.
	ContentStructure
	// ContentDataReplace moves rows only, into tables that exist, after
	// clearing them.
	ContentDataReplace
	// ContentDataAppend moves rows only, added to what the tables hold.
	ContentDataAppend
)

// Structure reports whether definitions move.
func (c Content) Structure() bool { return c == ContentAll || c == ContentStructure }

// Data reports whether rows move.
func (c Content) Data() bool { return c != ContentStructure }

// Read is how a source is read: [PerTable] or [Snapshot].
type Read interface{ read() }

// PerTable reads each table on its own, so tables and chunks of a table can
// be read in parallel. It is not one consistent read of the whole source.
type PerTable struct {
	// Lock locks each table while it is read (Caps.Lock).
	Lock bool
	// ChunkRows splits a table with more rows than this and a single integer
	// primary key into key ranges, each its own step. Zero does not split.
	ChunkRows int64
}

func (PerTable) read() {}

// Snapshot reads the whole selection in one transaction, as one step
// (Caps.Snapshot). Rows cannot be filtered in a snapshot.
type Snapshot struct{}

func (Snapshot) read() {}

// TableWork is a table chosen for a move and how its rows are narrowed.
type TableWork struct {
	Table  Table
	Filter RowFilter
}

// RowFilter narrows the rows of a table. The zero value keeps every row.
type RowFilter struct {
	// Where is a raw SQL condition, used as written.
	Where string
	// TimeColumn, with Since and Until, keeps rows in a time window. Since
	// is inclusive and Until exclusive; a zero time leaves that side open.
	TimeColumn string
	Since      time.Time
	Until      time.Time
	// Limit keeps at most this many rows: the last ones by TimeColumn when
	// it is set, otherwise by primary key.
	Limit int
}

// IsZero reports whether the filter keeps every row.
func (f RowFilter) IsZero() bool {
	return f.Where == "" && f.TimeColumn == "" && f.Limit == 0
}

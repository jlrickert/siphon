package engine

// DumpPlan is how a source is read: steps in the order they load, and the
// private files their commands need.
//
// Steps run in order. Consecutive steps of the same phase that are each
// marked Parallel may run at the same time; every other step runs alone.
type DumpPlan struct {
	Steps []Step
	// Files are small private files the commands name with FileRef, such as
	// a password option file. They are written 0600 in a new 0700 directory
	// just before the plan runs and removed after, and never in a dry run.
	Files map[string]string
	// Notices are what a person should know about the plan before it runs.
	Notices []Notice
}

// Step is one command that reads part of the source.
type Step struct {
	Phase Phase
	// Covers is what the step's output is, which decides what a restore of
	// some tables keeps and what a failed step takes with it.
	Covers Coverage
	// Chunk numbers the key ranges of a split table from 1; zero when the
	// table is not split.
	Chunk int

	Dump ToolCall
	// Rewrite names a rewrite of the dump's stream (Planner.Rewrite); empty
	// for none.
	Rewrite RewriteID
	// Prologue is sent to the load before the dump's stream.
	Prologue string
	// Cleanup is sent to the load when the step did not finish, also when
	// it was interrupted: for what a half-loaded step leaves that is worse
	// than nothing. A backup keeps it, so a restore has it too.
	Cleanup string

	// Parallel lets the step run beside its neighbours of the same phase.
	Parallel bool
	// Estimate is the bytes the step is expected to move, for progress.
	Estimate int64
}

// Phase is a step's place in a move: schema, data, triggers and so on, as
// the engine names them.
type Phase string

// Coverage is what a step's output is.
type Coverage struct {
	Kind CoverKind
	// Table is the table, as its Object.String, for a step of one table's
	// definition, rows or triggers. Empty for a step that covers a kind as a
	// whole (every view) or everything.
	Table string
}

// CoverKind is the kind of object a step covers.
type CoverKind string

const (
	CoverTable    CoverKind = "table"
	CoverTriggers CoverKind = "triggers"
	CoverViews    CoverKind = "views"
	CoverRoutines CoverKind = "routines"
	CoverEvents   CoverKind = "events"
	// CoverAll is a step whose output belongs to the whole selection, such
	// as PostgreSQL's definitions, dumped together because only pg_dump
	// knows an order they load in. A backup with one can only be restored
	// whole.
	CoverAll CoverKind = "all"
)

// ToolCall is a client program and how it is run. Tool is the program's
// canonical name (mariadb-dump, psql); where it is found is decided when the
// plan runs. Args and Env may hold FileRef references.
type ToolCall struct {
	Tool string
	Args []string
	Env  []string
}

// FileRef is how a command names one of its plan's Files; it is replaced by
// the file's path when the plan runs.
func FileRef(name string) string { return "{file:" + name + "}" }

// RewriteID names a stream rewrite of an engine.
type RewriteID string

// Loader is the command that loads a dump into a destination.
type Loader struct {
	Call ToolCall
	// Files are as DumpPlan.Files.
	Files   map[string]string
	Notices []Notice
}

// Notice is something a person should know: a warning about a plan, a
// setting a destination could not keep.
type Notice struct {
	// Code identifies the notice for programs (functions-missing).
	Code string
	// Subject is what it is about: a table, a view, a setting. Empty when it
	// is about the whole move.
	Subject string
	// Text says it to a person.
	Text string
}

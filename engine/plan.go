package engine

import (
	"io"
	"strconv"
)

// DumpPlan is how a source is read: steps in the order they load, and the
// private files their commands need.
//
// Steps run in order. Consecutive steps of the same phase that are each
// marked Parallel may run at the same time; every other step runs alone.
// Only loading has an order: a backup, which loads nothing, reads the steps
// of a plan in any order, several at once, and those that are Last after the
// others.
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
	// Rewrite changes the dump's stream on its way; nil for none.
	Rewrite Rewrite
	// Prologue is sent to the load before the dump's stream.
	Prologue string
	// Cleanup is sent to the load when the step did not finish, also when
	// it was interrupted: for what a half-loaded step leaves that is worse
	// than nothing. A backup keeps it, so a restore has it too.
	Cleanup string

	// Parallel lets the step run beside its neighbours of the same phase.
	Parallel bool
	// Last is a step that must read the source after every step that is not:
	// a sequence's value, which may not be behind the rows that were read.
	Last bool
	// Estimate is the bytes the step is expected to move, for progress.
	Estimate int64
}

// Phase is a step's place in a move: schema, data, triggers and so on, as
// the engine names them.
type Phase string

// Coverage is what a step's output is.
type Coverage struct {
	Kind CoverKind
	// Table is the table, for a step of one table's definition, rows or
	// triggers. Zero for a step that covers a kind as a whole (every view)
	// or everything.
	Table Object
}

// StepName names a step in messages: its phase, what it covers when that is
// one table, and its chunk when it is one of several.
func StepName(phase Phase, covers Coverage, chunk int) string {
	name := string(phase)
	if !covers.Table.IsZero() {
		name += " " + covers.Table.String()
	}
	if chunk > 0 {
		name += "#" + strconv.Itoa(chunk)
	}
	return name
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
	// knows an order they load in. A backup with one can be restored in part
	// only when the engine can take it apart (Divider).
	CoverAll CoverKind = "all"
)

// Separate reports whether what a step of this kind makes are things of their
// own, which the rest of a move does without when one of them fails.
func (k CoverKind) Separate() bool {
	switch k {
	case CoverTriggers, CoverViews, CoverRoutines, CoverEvents:
		return true
	}
	return false
}

// ToolCall is a client program and how it is run. Where the program is found
// is decided when the plan runs.
type ToolCall struct {
	// Tool is the program's canonical name (mariadb-dump, psql).
	Tool string
	// Aliases are other names it goes by, tried in order when it is not
	// installed under its own: mariadb-dump was mysqldump.
	Aliases []string
	// Args and Env may hold FileRef references.
	Args []string
	Env  []string
}

// FileRef is how a command names one of its plan's Files; it is replaced by
// the file's path when the plan runs.
func FileRef(name string) string { return "{file:" + name + "}" }

// Rewrite copies a dump's stream from r to w, changing it on the way, such
// as stripping definers.
type Rewrite func(r io.Reader, w io.Writer) error

// Loader is the command that loads a dump into a destination.
type Loader struct {
	Call ToolCall
	// Files are as DumpPlan.Files.
	Files   map[string]string
	Notices []Notice
	// Onward, when set, loads a step of views, routines, events or triggers in
	// place of Call. It carries on after a statement the server refuses, so
	// that one of them that cannot be made does not take the others with it.
	// Such a program ends as if nothing were wrong: Refused tells from its error
	// output that something was.
	Onward  *ToolCall
	Refused func(stderr string) bool
	// Restrict has the command take nothing but SQL from what goes through it,
	// for a program that obeys commands of its own too. What a backup holds
	// goes through it, as somebody else may have written that. It is nil where
	// Call alone sees to it.
	Restrict Rewrite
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

// The codes of the notices more than one engine gives.
const (
	// NoticeTriggersFire: only rows move, into tables that have triggers in
	// the source. The destination most likely has them too, and they fire
	// as the rows load.
	NoticeTriggersFire = "triggers-fire"
	// NoticeNotChunked: a table that was to be split into key ranges moves
	// in one piece.
	NoticeNotChunked = "not-chunked"
	// NoticeCharsetNotKept and NoticeCollationNotKept: a database was
	// created without the source's character set or collation.
	NoticeCharsetNotKept   = "charset-not-kept"
	NoticeCollationNotKept = "collation-not-kept"
	// NoticeToolOlder: the dump tool is of an older release than the
	// server.
	NoticeToolOlder = "tool-older"
	// NoticeToolOtherFamily: the dump tool is MySQL's and the server
	// MariaDB, or the other way round.
	NoticeToolOtherFamily = "tool-other-family"
)

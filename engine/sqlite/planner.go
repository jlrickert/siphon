package sqlite

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jlrickert/siphon/engine"
)

// The phases of a SQLite move, in the order they run. Indexes follow the
// rows, as an index is built faster over a full table; views and then
// triggers come last, so a trigger does not fire for every row loaded,
// and one on a view (INSTEAD OF) finds its view there.
const (
	// PhaseClear empties tables before rows are moved in their place.
	PhaseClear    engine.Phase = "clear"
	PhaseSchema   engine.Phase = "schema"
	PhaseData     engine.Phase = "data"
	PhaseIndexes  engine.Phase = "indexes"
	PhaseViews    engine.Phase = "views"
	PhaseTriggers engine.Phase = "triggers"
	// PhaseSnapshot is the one phase of a snapshot.
	PhaseSnapshot engine.Phase = "snapshot"
)

// Tool is the SQLite shell. It reads a database out and loads SQL in.
const Tool = "sqlite3"

// initFile is the plan file given to the shell as its startup file, in
// place of the user's ~/.sqliterc. It is empty: whatever that file sets
// (.echo, .timer, foreign keys) would change what is dumped or how it
// loads.
const initFile = "sqlite3-init"

// The codes of the notices a SQLite plan gives.
const (
	// NoticeTriggersFire: rows are moved into tables that exist, and the
	// triggers the source has on them are likely there too, firing for
	// every row.
	NoticeTriggersFire = "triggers-fire"
	// NoticeVirtualTables: the move holds virtual tables, or the tables
	// one keeps its content in.
	NoticeVirtualTables = "virtual-tables"
)

// planner is the SQLite planner. It is pure.
type planner struct{}

var _ engine.Planner = planner{}

// Rewrite fails: a SQLite plan names no rewrites.
func (planner) Rewrite(id engine.RewriteID) (engine.Rewrite, error) {
	return nil, fmt.Errorf("sqlite: no rewrite %q", id)
}

var errorLine = regexp.MustCompile(`^(Runtime error|Parse error|Error)\b`)

// ReduceError keeps the lines that name an error. The shell follows each
// with the statement that failed, which can carry rows.
func (planner) ReduceError(stderr string) string {
	var kept []string
	for line := range strings.SplitSeq(stderr, "\n") {
		if errorLine.MatchString(line) {
			kept = append(kept, strings.TrimSpace(line))
		}
	}
	if len(kept) == 0 {
		return engine.Excerpt(stderr)
	}
	return strings.Join(kept, " ")
}

// Loader is the shell on the destination file, reading SQL from its input.
// -bail stops at the first error, so the transaction each step is wrapped
// in never commits half of it; -safe refuses what a dump never needs
// (ATTACH, .shell, files read or written).
func (planner) Loader(dst engine.ToolAccess) (*engine.Loader, error) {
	if dst.Path == "" {
		return nil, errors.New("sqlite: the destination is not a database file")
	}
	return &engine.Loader{
		Call: engine.ToolCall{Tool: Tool, Args: []string{
			"-init", engine.FileRef(initFile), "-safe", "-batch", "-bail",
			"-cmd", ".timeout " + strconv.Itoa(busyTimeout), filePath(dst.Path),
		}},
		Files: map[string]string{initFile: ""},
	}, nil
}

// filePath keeps a path from being read by the shell as an option or a
// URI.
func filePath(path string) string {
	if strings.HasPrefix(path, "-") || strings.HasPrefix(path, "file:") {
		return "./" + path
	}
	return path
}

// Dump plans reading spec from the file src reaches: a step per phase and
// table, each the shell run read-only on the source with one argument per
// command, printing SQL that loads as one transaction. A snapshot is the
// same commands in one shell, after a BEGIN on the source, so they all
// read the same state.
func (p planner) Dump(spec engine.Spec, facts engine.Facts, src engine.ToolAccess) (*engine.DumpPlan, error) {
	if src.Path == "" {
		return nil, errors.New("sqlite: the source is not a database file")
	}
	f, _ := facts.(Facts)
	b := &build{spec: spec, facts: f, src: src.Path}
	plan := &engine.DumpPlan{Files: map[string]string{initFile: ""}, Notices: b.notices()}

	switch read := spec.Read.(type) {
	case engine.Snapshot:
		step, err := b.snapshot()
		if err != nil {
			return nil, err
		}
		plan.Steps = []engine.Step{step}
	case nil, engine.PerTable:
		if read, ok := read.(engine.PerTable); ok {
			if read.Lock {
				return nil, fmt.Errorf("sqlite: locking the tables read: %w", engine.ErrUnsupported)
			}
			if read.ChunkRows > 0 {
				return nil, fmt.Errorf("sqlite: rows in chunks: %w", engine.ErrUnsupported)
			}
		}
		for _, piece := range b.pieces() {
			step := engine.Step{Phase: piece.phase, Covers: piece.covers, Estimate: piece.estimate}
			if piece.clear != "" {
				// Nothing is read: the step is what it sends to the load.
				step.Prologue = "PRAGMA foreign_keys=OFF;\n" + piece.clear + "\n"
			} else {
				step.Dump = b.script(piece.body)
			}
			plan.Steps = append(plan.Steps, step)
		}
	default:
		return nil, fmt.Errorf("sqlite: unknown read %T", spec.Read)
	}
	return plan, nil
}

// build is the plan of one move as it is made.
type build struct {
	spec  engine.Spec
	facts Facts
	src   string
}

// piece is a step before it is a command: the shell's commands that print
// it, or, for a clear, the statement it is.
type piece struct {
	phase    engine.Phase
	covers   engine.Coverage
	body     []string
	clear    string
	estimate int64
}

// The shell runs each argument after the file as a command. A step's
// script prints SQL: text made by SELECTs in list mode, and rows in insert
// mode.

// printSQL returns a statement that prints text as it is.
func printSQL(text string) string { return "SELECT " + quoteLiteral(text) + ";" }

// definitions returns a statement that prints the CREATE statements of the
// objects matching where, a condition on sqlite_master, oldest first.
// Names are matched exactly: the shell's .schema takes a LIKE pattern.
//
// Carriage returns are taken out: the shell prints control characters in
// list mode as two visible characters (^M), which would turn a definition
// saved with Windows line endings into something that does not parse.
func definitions(where string) string {
	return "SELECT replace(sql, char(13), '') || ';' FROM sqlite_master WHERE sql IS NOT NULL AND " + where + " ORDER BY rowid;"
}

// script returns the command that runs a step's commands on the source
// and prints what they make as one transaction, with foreign keys off:
// tables arrive in no particular order.
func (b *build) script(body []string) engine.ToolCall {
	args := []string{
		"-init", engine.FileRef(initFile), "-safe", "-readonly", "-batch", "-bail", filePath(b.src),
		".timeout " + strconv.Itoa(busyTimeout), ".headers off", ".mode list",
		printSQL("PRAGMA foreign_keys=OFF;"), printSQL("BEGIN;"),
	}
	args = append(args, body...)
	args = append(args, printSQL("COMMIT;"))
	return engine.ToolCall{Tool: Tool, Args: args}
}

// pieces returns the move's steps in order.
func (b *build) pieces() []piece {
	spec := b.spec
	var clear, schema, data, indexes, views, triggers []piece
	table := func(name string) engine.Coverage { return engine.Coverage{Kind: engine.CoverTable, Table: name} }

	for _, work := range spec.Tables {
		name := work.Table.Name
		named := "name = " + quoteLiteral(name)
		if spec.Content == engine.ContentDataReplace {
			clear = append(clear, piece{phase: PhaseClear, covers: table(name), clear: "DELETE FROM " + quoteIdent(name) + ";"})
		}
		if spec.Content.Structure() {
			schema = append(schema, piece{phase: PhaseSchema, covers: table(name), body: []string{
				printSQL("DROP TABLE IF EXISTS " + quoteIdent(name) + ";"),
				definitions("type = 'table' AND " + named),
			}})
			if b.facts.Indexed == nil || b.facts.Indexed[name] {
				indexes = append(indexes, piece{phase: PhaseIndexes, covers: table(name), body: []string{
					definitions("type = 'index' AND tbl_" + named),
				}})
			}
		}
		if spec.Content.Data() {
			data = append(data, piece{phase: PhaseData, covers: table(name), body: b.rows(work), estimate: work.Table.Bytes})
		}
	}

	if len(spec.Views) > 0 {
		names := make([]string, len(spec.Views))
		for i, view := range spec.Views {
			names[i] = view.Name
		}
		views = append(views, piece{phase: PhaseViews, covers: engine.Coverage{Kind: engine.CoverViews}, body: recreate("VIEW", "view", names)})
	}

	byTable := map[string][]string{}
	var order []string
	for _, trigger := range spec.Triggers {
		if _, seen := byTable[trigger.Table]; !seen {
			order = append(order, trigger.Table)
		}
		byTable[trigger.Table] = append(byTable[trigger.Table], trigger.Name)
	}
	for _, name := range order {
		triggers = append(triggers, piece{
			phase: PhaseTriggers, covers: engine.Coverage{Kind: engine.CoverTriggers, Table: name},
			body: recreate("TRIGGER", "trigger", byTable[name]),
		})
	}

	return slices.Concat(clear, schema, data, indexes, views, triggers)
}

// recreate returns commands that print, for the named objects of one
// kind, a DROP of each and then their definitions.
func recreate(keyword, kind string, names []string) []string {
	body := make([]string, 0, len(names)+1)
	literals := make([]string, len(names))
	for i, name := range names {
		body = append(body, printSQL("DROP "+keyword+" IF EXISTS "+quoteIdent(name)+";"))
		literals[i] = quoteLiteral(name)
	}
	return append(body, definitions("type = "+quoteLiteral(kind)+" AND name IN ("+strings.Join(literals, ", ")+")"))
}

// rows returns the commands that print a table's rows as INSERTs, and its
// AUTOINCREMENT counter.
//
// The shell's insert mode does the quoting, with one loss it shares with
// the shell's own .dump: text is cut at a NUL character.
func (b *build) rows(work engine.TableWork) []string {
	table := work.Table
	columns := make([]string, len(table.Columns))
	for i, column := range table.Columns {
		columns[i] = quoteIdent(column.Name)
	}
	list := strings.Join(columns, ", ")
	if list == "" {
		list = "*"
	}
	body := []string{
		// With headers on, each INSERT names its columns, so the destination
		// table may have them in another order.
		".headers on",
		".mode insert " + dotQuote(table.Name),
		"SELECT " + list + " FROM " + quoteIdent(table.Name) + selectTail(table, work.Filter) + ";",
		".headers off",
		".mode list",
	}
	if b.facts.Sequenced[table.Name] {
		// The counter may be ahead of the largest key, as rows at the end
		// were deleted. It is never moved back: AUTOINCREMENT promises a key
		// is not used twice, also in the destination.
		name := quoteLiteral(table.Name)
		body = append(body,
			"SELECT 'UPDATE sqlite_sequence SET seq = max(seq, ' || seq || ') WHERE name = ' || quote(name) || ';' || char(10) || "+
				"'INSERT INTO sqlite_sequence(name, seq) SELECT ' || quote(name) || ', ' || seq || "+
				"' WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = ' || quote(name) || ');' "+
				"FROM sqlite_sequence WHERE name = "+name+";")
	}
	return body
}

// snapshot plans the move as one script, read in one transaction.
func (b *build) snapshot() (engine.Step, error) {
	for _, work := range b.spec.Tables {
		if !work.Filter.IsZero() {
			return engine.Step{}, fmt.Errorf("sqlite: a snapshot cannot filter rows (table %s): it is one read of the whole selection", work.Table.Name)
		}
	}
	pieces := b.pieces()
	if len(pieces) == 0 {
		return engine.Step{}, errors.New("sqlite: nothing is selected for the snapshot")
	}
	// The shell's own transaction on the source, so every command of the
	// script reads the same state.
	body := []string{"BEGIN;"}
	var estimate int64
	for _, piece := range pieces {
		if piece.clear != "" {
			body = append(body, printSQL(piece.clear))
			continue
		}
		body = append(body, piece.body...)
		estimate += piece.estimate
	}
	return engine.Step{
		Phase: PhaseSnapshot, Covers: engine.Coverage{Kind: engine.CoverAll},
		Dump: b.script(body), Estimate: estimate,
	}, nil
}

// notices are what a person should know about the move before it runs.
func (b *build) notices() []engine.Notice {
	var notices []engine.Notice
	var triggered, virtual []string
	for _, work := range b.spec.Tables {
		name := work.Table.Name
		if !b.spec.Content.Structure() && b.facts.Triggered[name] {
			triggered = append(triggered, name)
		}
		if b.facts.Virtual[name] || b.shadow(name) {
			virtual = append(virtual, name)
		}
	}
	if len(triggered) > 0 {
		notices = append(notices, engine.Notice{
			Code: NoticeTriggersFire, Subject: strings.Join(triggered, ", "),
			Text: "only rows move, and SQLite cannot turn triggers off: the triggers the destination has on " +
				strings.Join(triggered, ", ") + " fire for every row loaded",
		})
	}
	if len(virtual) > 0 {
		notices = append(notices, engine.Notice{
			Code: NoticeVirtualTables, Subject: strings.Join(virtual, ", "),
			Text: "virtual tables, and the tables they keep their content in, are moved as plain tables and may not load: " +
				strings.Join(virtual, ", "),
		})
	}
	return notices
}

// shadow reports whether name is a table a virtual table keeps its content
// in: SQLite names those after the virtual table and an underscore.
func (b *build) shadow(name string) bool {
	for virtual := range b.facts.Virtual {
		if strings.HasPrefix(name, virtual+"_") {
			return true
		}
	}
	return false
}

// selectTail renders a row filter as what follows the table in a SELECT.
// It is empty when every row is kept.
//
// SQLite has no time type. A column declared as an integer is taken to
// hold seconds since 1970; any other is compared as the text
// 'YYYY-MM-DD HH:MM:SS' in UTC, the form SQLite's own date functions
// write.
func selectTail(table engine.Table, filter engine.RowFilter) string {
	return filter.SelectTail(table, "", filterSyntax)
}

var filterSyntax = engine.FilterSyntax{
	QuoteIdent:  quoteIdent,
	IsInteger:   isInteger,
	TimeLiteral: func(t time.Time) string { return "'" + t.UTC().Format("2006-01-02 15:04:05") + "'" },
}

// isInteger reports whether a declared column type has integer affinity,
// by SQLite's own rule: it contains INT.
func isInteger(columnType string) bool {
	return strings.Contains(strings.ToUpper(columnType), "INT")
}

var dotEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// dotQuote writes text as one argument of a shell dot-command.
func dotQuote(text string) string { return `"` + dotEscaper.Replace(text) + `"` }

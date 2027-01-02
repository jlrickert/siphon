package postgres

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
	"github.com/jlrickert/siphon/internal/topo"
)

// The phases of a PostgreSQL move, in the order they run. They follow the
// sections pg_dump divides a database into: what has to be there before
// rows can be loaded, the rows, and then indexes, constraints and triggers,
// which are cheaper and safer to add to tables that are already full.
const (
	// PhaseDrop removes what the move is about to create.
	PhaseDrop engine.Phase = "drop"
	// PhaseClear empties tables before rows alone replace theirs.
	PhaseClear   engine.Phase = "clear"
	PhasePreData engine.Phase = "pre-data"
	PhaseData    engine.Phase = "data"
	// PhaseSequences sets the sequences, once every row has been read: one
	// read earlier could be behind rows that were still to come.
	PhaseSequences engine.Phase = "sequences"
	PhasePostData  engine.Phase = "post-data"
	// PhaseSnapshot is the one dump of a snapshot.
	PhaseSnapshot engine.Phase = "snapshot"
)

// The client programs, by their canonical names.
const (
	DumpTool = "pg_dump"
	LoadTool = "psql"
)

// The plan files the passwords are written into, as password files.
const (
	srcPassFile = "source.pgpass"
	dstPassFile = "destination.pgpass"
)

// The codes of the notices a plan gives.
const (
	NoticeKeysNotValid   = "keys-not-valid"
	NoticeKeysOutside    = "keys-outside"
	NoticeLargeObjects   = "large-objects"
	NoticeTriggersKept   = "triggers-kept"
	NoticeForeignKeyLoop = "foreign-key-cycle"
	NoticeExtensionRows  = "extension-rows"
)

// planner is pure: what it needs to know of the source beyond the spec is in
// its Facts.
type planner struct{}

// Dump plans reading spec from the source src reaches.
func (planner) Dump(spec engine.Spec, facts engine.Facts, src engine.ToolAccess) (*engine.DumpPlan, error) {
	f, err := enginekit.ReadFacts[Facts](engine.PostgreSQL, facts)
	if err != nil {
		return nil, err
	}
	if err := enginekit.CheckFilters(spec, filterSyntax); err != nil {
		return nil, err
	}
	p := &plan{spec: spec, facts: f, out: &engine.DumpPlan{Files: map[string]string{}}}
	p.keepExtensionRows()
	if p.srcArgs, p.srcEnv, err = connection(src, srcPassFile, p.out.Files); err != nil {
		return nil, err
	}
	p.warnTriggers()
	if _, snapshot := spec.Read.(engine.Snapshot); f.LargeObjects && spec.Content.Data() && (!snapshot || !spec.Others) {
		p.notice(NoticeLargeObjects, "", "the source holds large objects, which are not moved: only a snapshot of the whole database takes them")
	}

	switch read := spec.Read.(type) {
	case engine.Snapshot:
		if err := p.snapshot(); err != nil {
			return nil, err
		}
	case nil, engine.PerTable:
		if read, ok := read.(engine.PerTable); ok && read.Lock {
			return nil, fmt.Errorf("postgresql: locking tables: %w; pg_dump reads one state of each table without blocking writers", engine.ErrUnsupported)
		}
		if err := p.phases(); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("postgresql: unknown read %T", spec.Read)
	}
	return p.out, nil
}

// Loader plans the psql that loads a dump into dst. Each stream is one
// transaction that stops at its first error, so a step that fails leaves
// nothing of itself behind.
func (planner) Loader(dst engine.ToolAccess) (*engine.Loader, error) {
	files := map[string]string{}
	args, env, err := connection(dst, dstPassFile, files)
	if err != nil {
		return nil, err
	}
	args = append(args, "--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--single-transaction")
	return &engine.Loader{Call: engine.ToolCall{Tool: LoadTool, Args: args, Env: env}, Files: files, Restrict: restrict}, nil
}

var messagePrefix = regexp.MustCompile(`^psql:[^ ]*:\d+: `)

// ReduceError keeps the lines that say what went wrong and drops those that
// show where: a COPY's context and a statement's text carry rows. What is
// kept is cut down like any long message, as a DETAIL can list every object
// that depends on another.
func (planner) ReduceError(stderr string) string {
	var kept []string
	for line := range strings.SplitSeq(stderr, "\n") {
		line = messagePrefix.ReplaceAllString(strings.TrimSpace(line), "")
		for _, marker := range []string{"ERROR:", "FATAL:", "DETAIL:", "HINT:", "error:", "fatal:"} {
			if strings.Contains(line, marker) {
				kept = append(kept, strings.Join(strings.Fields(line), " "))
				break
			}
		}
	}
	if len(kept) == 0 {
		return enginekit.Excerpt(stderr)
	}
	if slices.ContainsFunc(kept, func(line string) bool { return strings.Contains(line, "because other objects depend on it") }) {
		// The server suggests CASCADE, which would take the dependents with
		// it. There is a way that keeps them.
		kept = slices.DeleteFunc(kept, func(line string) bool {
			return strings.HasPrefix(line, "HINT:") && strings.Contains(line, "CASCADE")
		})
		kept = append(kept, "(a data-only move replaces a table's rows without dropping it)")
	}
	return enginekit.Excerpt(strings.Join(kept, " "))
}

// connection returns the arguments and environment that connect a client
// program to access, and writes its password file into files.
//
// The password is in a password file the plan writes, so it is in neither
// the arguments nor the environment, and the user's own ~/.pgpass is not
// read. An agent session asks for no password, and gets no file. Either
// way --no-password makes a password that is asked for and not there an
// error instead of a prompt nobody answers.
//
// What the environment siphon runs in could change is set: PGPASSWORD,
// which libpq would take over the file, and PGHOSTADDR, which would send
// the program somewhere other than the host it is given, are emptied.
func connection(access engine.ToolAccess, passFile string, files map[string]string) (args, env []string, err error) {
	if access.Database == "" {
		return nil, nil, errors.New("postgresql: the client programs were given no database")
	}
	host, port, err := toolAddress(access)
	if err != nil {
		return nil, nil, err
	}
	args = []string{"--host=" + host, "--port=" + strconv.Itoa(port)}
	if access.Login.User != "" {
		args = append(args, "--username="+access.Login.User)
	}
	args = append(args, "--dbname="+access.Database, "--no-password")
	env = []string{"PGPASSWORD=", "PGHOSTADDR=", "PGCLIENTENCODING=UTF8"}
	if !access.Login.Preauthenticated {
		content := ""
		if access.Login.Password != "" {
			content = "*:*:*:*:" + passEscaper.Replace(access.Login.Password) + "\n"
		}
		files[passFile] = content
		env = append(env, "PGPASSFILE="+engine.FileRef(passFile))
	}
	return args, env, nil
}

var passEscaper = strings.NewReplacer(`\`, `\\`, `:`, `\:`)

// toolAddress is the host and port the client programs are given. For a
// socket the host is its directory and the port the one in its name, as
// libpq finds sockets.
func toolAddress(access engine.ToolAccess) (string, int, error) {
	switch {
	case access.Socket != "":
		name := filepath.Base(access.Socket)
		suffix, ok := strings.CutPrefix(name, socketPrefix)
		if !ok {
			return "", 0, fmt.Errorf("postgresql: socket %q is not named %s<port>, as PostgreSQL's clients find one", access.Socket, socketPrefix)
		}
		port, err := strconv.Atoi(suffix)
		if err != nil || port <= 0 || port > 65535 {
			return "", 0, fmt.Errorf("postgresql: socket %q does not end in a port", access.Socket)
		}
		return filepath.Dir(access.Socket), port, nil
	case access.Host != "":
		port := access.Port
		if port == 0 {
			port = DefaultPort
		}
		return access.Host, port, nil
	case access.Path != "":
		return "", 0, fmt.Errorf("postgresql: %s is a file, and a PostgreSQL database is on a server", access.Path)
	}
	return "", 0, errors.New("postgresql: the client programs were given nowhere to connect")
}

// plan is one plan being made.
type plan struct {
	spec  engine.Spec
	facts Facts
	out   *engine.DumpPlan

	srcArgs []string
	srcEnv  []string
}

func (p *plan) notice(code, subject, format string, args ...any) {
	p.out.Notices = append(p.out.Notices, engine.Notice{Code: code, Subject: subject, Text: fmt.Sprintf(format, args...)})
}

func (p *plan) add(step engine.Step) { p.out.Steps = append(p.out.Steps, step) }

// dump returns a pg_dump call. Owners and privileges are left out unless
// the move keeps definers.
func (p *plan) dump(options ...string) engine.ToolCall {
	args := slices.Clone(p.srcArgs)
	if !p.spec.KeepDefiner {
		args = append(args, "--no-owner", "--no-privileges")
	}
	return engine.ToolCall{Tool: DumpTool, Args: append(args, options...), Env: slices.Clone(p.srcEnv)}
}

// readOnly makes every later transaction of a psql session read-only.
const readOnly = "SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY"

// rowSettings are what pg_dump sets for itself before it reads rows: that no
// timeout of the login's or the database's cuts a long read short, how values
// are written, and that the server refuses to read a table whose policies
// hide rows from the login instead of leaving those rows out. They are
// statements, not startup options, as a session that is logged in already may
// not pass those on.
const rowSettings = "SET statement_timeout = 0; SET lock_timeout = 0; SET idle_in_transaction_session_timeout = 0; " +
	timeoutGuarded + " SET client_encoding = 'UTF8'; SET datestyle = 'ISO'; SET intervalstyle = 'postgres'; " +
	"SET timezone = 'UTC'; SET extra_float_digits = 3; SET synchronize_seqscans = off; SET row_security = off"

// qualifiedNames has values that are names (regclass and its like) written
// with their schemas. A raw Where is read under the login's own search path.
const qualifiedNames = "SET search_path = ''"

// loadSettings open the load of a query's rows, as the top of a dump does.
const loadSettings = "SET statement_timeout = 0;\nSET lock_timeout = 0;\nSET idle_in_transaction_session_timeout = 0;\n" +
	timeoutGuarded + "\nSET client_encoding = 'UTF8';\nSET standard_conforming_strings = on;\n" +
	"SET xmloption = content;\nSET client_min_messages = warning;\nSET row_security = off;\n"

// extended has psql send the next statement in the extended protocol, which
// refuses several statements in one (psql 16 and later).
const extended = `\bind`

// query returns a psql call on the source whose output is the unaligned
// results of the statements, one after another. Each statement is a
// --command of its own, which psql sends as written; extended before one
// sends it in the extended protocol. Nothing the session runs can write:
// its transactions are read-only on the server.
func (p *plan) query(statements ...string) engine.ToolCall {
	args := slices.Clone(p.srcArgs)
	args = append(args, "--no-psqlrc", "--quiet", "--no-align", "--tuples-only", "--set=ON_ERROR_STOP=1",
		"--command="+readOnly, "--command="+rowSettings)
	for _, statement := range statements {
		args = append(args, "--command="+statement)
	}
	env := append(slices.Clone(p.srcEnv), "PGOPTIONS=-c default_transaction_read_only=on")
	return engine.ToolCall{Tool: LoadTool, Args: args, Env: env}
}

// selectors returns the pg_dump arguments that narrow a dump to the move's
// tables and views, and whether there is anything to dump at all.
//
// A move that takes the rest of the database too (types, functions,
// extensions) is the whole database less what was left out, because
// pg_dump can only pick tables: naming one leaves out everything that is
// not a table, also the types and functions the tables use.
func (p *plan) selectors() ([]string, bool) {
	var args []string
	if p.spec.Others {
		for _, o := range p.facts.Excluded {
			args = append(args, "--exclude-table="+qualified(o))
		}
		return args, true
	}
	for _, work := range p.spec.Tables {
		args = append(args, "--table="+qualified(work.Table.Object))
	}
	for _, view := range p.spec.Views {
		args = append(args, "--table="+qualified(view))
	}
	return args, len(args) > 0
}

// warnTriggers says so when triggers are not treated as the move asked.
func (p *plan) warnTriggers() {
	wanted := map[engine.Trigger]bool{}
	for _, trigger := range p.spec.Triggers {
		wanted[trigger] = true
	}
	var tables []string
	for _, trigger := range p.facts.Triggers {
		name := trigger.Table.String()
		if (!p.spec.Content.Structure() || !wanted[trigger]) && !slices.Contains(tables, name) {
			tables = append(tables, name)
		}
	}
	if len(tables) == 0 {
		return
	}
	slices.Sort(tables)
	list := strings.Join(tables, ", ")
	if p.spec.Content.Structure() {
		p.notice(NoticeTriggersKept, list, "triggers cannot be left out for PostgreSQL; they are created with: %s", list)
	} else {
		p.notice(engine.NoticeTriggersFire, list,
			"the source has triggers on these tables; if the destination has them too they fire for every row loaded, and only a superuser could turn them off: %s", list)
	}
}

// warnOutside says so when tables of the move have foreign keys to tables
// that it does not take.
func (p *plan) warnOutside() {
	if len(p.facts.Outside) == 0 {
		return
	}
	var tables, keys []string
	for _, key := range p.facts.Outside {
		if to := key.To.String(); !slices.Contains(tables, to) {
			tables = append(tables, to)
		}
		if pair := key.Table.String() + " to " + key.To.String(); !slices.Contains(keys, pair) {
			keys = append(keys, pair)
		}
	}
	slices.Sort(tables)
	p.notice(NoticeKeysOutside, strings.Join(tables, ", "),
		"foreign keys point at tables that are not moved; they are left out where the destination has no table that fits, and created NOT VALID where its rows do not fit: %s",
		strings.Join(keys, ", "))
}

func (p *plan) filtersRows() bool {
	for _, work := range p.spec.Tables {
		if !work.Filter.IsZero() {
			return true
		}
	}
	return false
}

// keepExtensionRows takes the tables of extensions out of a move that
// replaces rows. An extension fills its tables itself, and a dump has only
// the rows it says are the user's: emptied, they would stay without the
// others.
func (p *plan) keepExtensionRows() {
	if p.spec.Content != engine.ContentDataReplace {
		return
	}
	var kept []string
	p.spec.Tables = slices.DeleteFunc(slices.Clone(p.spec.Tables), func(work engine.TableWork) bool {
		name := work.Table.String()
		if !slices.Contains(p.facts.Extension, name) {
			return false
		}
		kept = append(kept, name)
		return true
	})
	if len(kept) > 0 {
		list := strings.Join(kept, ", ")
		p.notice(NoticeExtensionRows, list, "these tables belong to extensions, which fill them; the destination keeps the rows it has in: %s", list)
	}
}

// clearSQL empties the move's tables in one statement, as tables tied by
// foreign keys have to be. It is empty when there is none to empty.
//
// A table is emptied with its partitions and children, also those only the
// destination has. One with some that were left out (Split) is not: those of
// them that move are emptied on their own.
func (p *plan) clearSQL() string {
	var names []string
	for _, work := range p.spec.Tables {
		name := qualified(work.Table.Object)
		switch partitioned, split := p.facts.Split[work.Table.String()]; {
		case !split:
			names = append(names, name)
		case !partitioned:
			names = append(names, "ONLY "+name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "TRUNCATE TABLE " + strings.Join(names, ", ") + ";\n"
}

// all is what a step of definitions covers: they are dumped together, as
// only pg_dump knows an order they load in.
var all = engine.Coverage{Kind: engine.CoverAll}

func tableCover(table engine.Table) engine.Coverage {
	return engine.Coverage{Kind: engine.CoverTable, Table: table.Object}
}

// phases plans a move section by section, with the rows of each table as
// steps of their own.
func (p *plan) phases() error {
	spec := p.spec
	structure, data := spec.Content.Structure(), spec.Content.Data()
	selectors, some := p.selectors()
	if structure && !some && len(spec.Triggers) > 0 {
		return fmt.Errorf("postgresql: triggers are dumped with their tables, and no table is selected: %w", engine.ErrUnsupported)
	}

	if structure && some {
		// Everything goes before anything is created: a table cannot be
		// dropped while another's foreign key points at it, and only a dump
		// of every section drops in an order that works. Nothing is dropped
		// with CASCADE, which would take with it what was not selected.
		p.add(engine.Step{
			Phase: PhaseDrop, Covers: all, Rewrite: keepDrops,
			Dump: p.dump(append([]string{"--schema-only", "--clean", "--if-exists"}, selectors...)...),
		})
		p.add(engine.Step{
			Phase: PhasePreData, Covers: all, Rewrite: fixHeader,
			Dump: p.dump(append([]string{"--section=pre-data"}, selectors...)...),
		})
	}

	if data && len(spec.Tables) > 0 {
		if spec.Content == engine.ContentDataReplace {
			if clear := p.clearSQL(); clear != "" {
				p.add(engine.Step{Phase: PhaseClear, Covers: all, Prologue: clear})
			}
		}
		tables := spec.Tables
		if !structure {
			// The destination's foreign keys are in force, so a table loads
			// after the tables it refers to, one at a time.
			tables = p.inKeyOrder(tables)
		}
		for _, work := range tables {
			p.dataSteps(work)
		}
	}
	if data {
		p.sequences()
	}

	if structure && some {
		rewrite := engine.Rewrite(fixHeader)
		if data && p.filtersRows() {
			// A foreign key cannot be added over rows that break it, and rows
			// a filter left behind make such rows.
			rewrite = uncheckKeys
			p.notice(NoticeKeysNotValid, "",
				"rows are filtered, so foreign keys are created NOT VALID: they hold for rows written from now on, and the rows loaded were not checked")
		}
		p.warnOutside()
		p.add(engine.Step{
			Phase: PhasePostData, Covers: all, Rewrite: guarding(rewrite, p.facts.Outside),
			Dump: p.dump(append([]string{"--section=post-data"}, selectors...)...),
		})
	}
	return nil
}

// dataSteps plans the rows of one table: a query of them, or one for each
// range of its key, or pg_dump where a query will not do (readsByQuery).
func (p *plan) dataSteps(work engine.TableWork) {
	table := work.Table
	step := engine.Step{Phase: PhaseData, Covers: tableCover(table), Parallel: p.spec.Content.Structure(), Estimate: table.Bytes}
	if !p.facts.readsByQuery(work) {
		step.Rewrite, step.Dump = p.rowsRewrite(), p.dump(append([]string{"--data-only", "--table=" + qualified(table.Object)},
			withoutValues(p.facts.Sequences[work.Table.String()])...)...)
		p.add(step)
		return
	}
	ranges := p.chunkRanges(work)
	if len(ranges) == 0 {
		step.Dump = p.copyQuery(table, work.Filter, "")
		p.add(step)
		return
	}
	step.Estimate /= int64(len(ranges))
	for i, bounds := range ranges {
		step.Chunk, step.Dump = i+1, p.copyQuery(table, work.Filter, bounds)
		p.add(step)
	}
}

// rowsRewrite is the rewrite of a pg_dump of rows: without structure they
// go into tables that are there, triggers and all, which fire for them
// under the destination's own search path, as they do for rows a query
// step writes.
func (p *plan) rowsRewrite() engine.Rewrite {
	if p.spec.Content.Structure() {
		return fixHeader
	}
	return keepSearchPath
}

// chunkRanges splits a table into conditions on its key that together
// cover every row. It returns nil when the table moves in one piece.
func (p *plan) chunkRanges(work engine.TableWork) []string {
	key, ok := chunkKey(p.spec, work)
	if !ok {
		return nil
	}
	r, ok := p.facts.Ranges[work.Table.String()]
	if !ok {
		return nil
	}
	read, _ := p.spec.Read.(engine.PerTable)
	return enginekit.SplitRange(quoteIdent(key), r.Low, r.High, work.Table.Rows, read.ChunkRows)
}

// copyQuery returns the call that writes some rows of a table as a COPY the
// destination loads: the statement, the rows, and the end marker.
func (p *plan) copyQuery(table engine.Table, filter engine.RowFilter, bounds string) engine.ToolCall {
	name := qualified(table.Object)
	generated := p.facts.Generated[table.String()]
	columns := make([]string, 0, len(table.Columns))
	for _, column := range table.Columns {
		if !slices.Contains(generated, column.Name) {
			columns = append(columns, quoteIdent(column.Name))
		}
	}
	list := strings.Join(columns, ", ")
	if list == "" {
		list = "*"
	}
	// ONLY: rows held by a table's partitions or children belong to those
	// tables' own steps.
	rows := "SELECT " + list + " FROM ONLY " + name + selectTail(table, filter, bounds)
	header := loadSettings + "COPY " + name
	if len(columns) > 0 {
		header += " (" + list + ")"
	}
	statements := []string{"SELECT " + quoteLiteral(header+" FROM stdin;")}
	if filter.Where != "" {
		// The rows go in the extended protocol: a raw Where is part of the
		// statement, and there it cannot end the statement and start
		// another, as in the simple protocol, where one could also end the
		// read-only transaction and switch the session back.
		statements = append(statements, extended)
	} else {
		statements = append(statements, qualifiedNames)
	}
	return p.query(append(statements, "COPY ("+rows+") TO STDOUT", `SELECT chr(92) || '.'`)...)
}

// withoutValues are the pg_dump arguments that leave sequences' values out of
// a dump of rows, which would set them whatever the destination's are.
func withoutValues(sequences []engine.Object) []string {
	args := make([]string, len(sequences))
	for i, sequence := range sequences {
		args[i] = "--exclude-table-data=" + qualified(sequence)
	}
	return args
}

// sequencesPerStep keeps a step's command line to a length every system
// takes.
const sequencesPerStep = 500

// sequences plans giving the destination's sequences the source's values: a
// sequence the move creates exactly that, and one that was there never one
// it is past, as other rows may have been given what it would then give out
// again.
func (p *plan) sequences() {
	owned := []engine.Object{}
	for _, work := range p.spec.Tables {
		owned = append(owned, p.facts.Sequences[work.Table.String()]...)
	}
	var statements []string
	for _, sequence := range append(owned, p.facts.Loose...) {
		if p.spec.Content.Structure() {
			statements = append(statements, setSequence(sequence))
		} else {
			statements = append(statements, advanceSequence(sequence))
		}
	}
	for _, sequence := range p.facts.Shared {
		statements = append(statements, advanceSequence(sequence))
	}
	chunk := 0
	for part := range slices.Chunk(statements, sequencesPerStep) {
		if len(statements) > sequencesPerStep {
			chunk++
		}
		p.add(engine.Step{Phase: PhaseSequences, Covers: all, Chunk: chunk, Last: true, Dump: p.query(part...)})
	}
}

// setSequence returns the query that writes a statement giving a sequence the
// value it has.
func setSequence(sequence engine.Object) string {
	name := qualified(sequence)
	return "SELECT format('SELECT pg_catalog.setval(%L, %s, %L);', " + quoteLiteral(name) + ", last_value, is_called) FROM " + name
}

// advanceSequence is setSequence for a sequence that may be ahead of the
// source's, and then stays where it is, or missing.
func advanceSequence(sequence engine.Object) string {
	statement := quoteLiteral("DO " + quoteLiteral(advanceBody(sequence)) + ";")
	return "SELECT replace(replace(" + statement + ", '@value@', last_value::text), '@called@', is_called::text) FROM " + qualified(sequence)
}

// advanceBody is the block that gives a sequence the value @value@, and
// whether that was given out (@called@), unless it is past it or missing.
func advanceBody(sequence engine.Object) string {
	name := qualified(sequence)
	literal := quoteLiteral(name)
	return `
DECLARE
  behind boolean;
BEGIN
  IF pg_catalog.to_regclass(` + literal + `) IS NULL THEN
    RETURN;
  END IF;
  SELECT CASE WHEN q.seqincrement > 0 THEN s.last_value < @value@ ELSE s.last_value > @value@ END
      OR (s.last_value = @value@ AND NOT s.is_called)
    INTO behind FROM ` + name + ` s, pg_catalog.pg_sequence q WHERE q.seqrelid = pg_catalog.to_regclass(` + literal + `);
  IF behind THEN
    PERFORM pg_catalog.setval(` + literal + `, @value@, '@called@');
  END IF;
END
`
}

// selectTail writes a row filter, and a chunk's bounds, as what follows the
// table in a SELECT. It is empty when every row is kept.
//
// Times are written in UTC with their offset, so a timestamptz column
// compares exactly; a timestamp column has no zone and is compared as
// written.
func selectTail(table engine.Table, filter engine.RowFilter, bounds string) string {
	return enginekit.SelectTail(filter, table, bounds, filterSyntax)
}

var filterSyntax = enginekit.FilterSyntax{
	QuoteIdent:  quoteIdent,
	IsInteger:   isInteger,
	TimeLiteral: func(t time.Time) string { return "'" + t.UTC().Format("2006-01-02 15:04:05.999999") + "+00'" },
	Quotes:      `'"`,
	// It starts a string of its own kind: $$ or $tag$.
	Refused: "$",
}

// inKeyOrder sorts tables so that each comes after the tables its foreign
// keys refer to. Tables that refer to each other in a circle keep the
// order they came in, and a notice says so.
func (p *plan) inKeyOrder(tables []engine.TableWork) []engine.TableWork {
	if len(tables) < 2 {
		return tables
	}
	byName := map[string]engine.TableWork{}
	dependencies := make([]topo.TableDependency, len(tables))
	for i, work := range tables {
		name := work.Table.String()
		byName[name] = work
		dependencies[i] = topo.TableDependency{Table: name, DependsOn: p.facts.References[name]}
	}
	order, err := topo.TopoSort(dependencies)
	if err != nil {
		p.notice(NoticeForeignKeyLoop, "", "the tables' foreign keys form a circle, so no load order satisfies them all")
		return tables
	}
	sorted := make([]engine.TableWork, 0, len(tables))
	for _, name := range order {
		if work, ok := byName[name]; ok {
			sorted = append(sorted, work)
		}
	}
	return sorted
}

// snapshot plans a move as one dump, which pg_dump reads in one
// transaction.
func (p *plan) snapshot() error {
	spec := p.spec
	var bytes int64
	for _, work := range spec.Tables {
		if !work.Filter.IsZero() {
			return fmt.Errorf("postgresql: a snapshot cannot filter rows (table %s); one dump reads every table the same way", work.Table)
		}
		bytes += work.Table.Bytes
	}
	selectors, some := p.selectors()
	if !some {
		return errors.New("postgresql: nothing is selected for the snapshot")
	}
	var options []string
	switch spec.Content {
	case engine.ContentAll:
		options = []string{"--clean", "--if-exists"}
	case engine.ContentStructure:
		options = []string{"--schema-only", "--clean", "--if-exists"}
	default:
		options = []string{"--data-only"}
	}
	rewrite := p.rowsRewrite()
	if spec.Content.Structure() {
		rewrite = guarding(fixRemovals, p.facts.Outside)
		p.warnOutside()
	}
	if !spec.Content.Structure() {
		for _, work := range spec.Tables {
			options = append(options, withoutValues(p.facts.Sequences[work.Table.String()])...)
		}
	}
	step := engine.Step{
		Phase: PhaseSnapshot, Covers: all, Rewrite: rewrite, Estimate: bytes,
		Dump: p.dump(append(options, selectors...)...),
	}
	if spec.Content == engine.ContentDataReplace && len(spec.Tables) > 0 {
		step.Prologue = p.clearSQL()
	}
	p.add(step)
	if !spec.Content.Structure() {
		p.sequences()
	}
	return nil
}

// quoteIdent quotes a name as SQL and pg_dump's patterns both read it.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// quoteLiteral writes text as a string constant. The E form is exact
// whatever standard_conforming_strings is.
func quoteLiteral(text string) string {
	if !strings.Contains(text, `\`) {
		return "'" + strings.ReplaceAll(text, "'", "''") + "'"
	}
	return "E'" + strings.NewReplacer(`\`, `\\`, "'", "''").Replace(text) + "'"
}

// qualified writes an object's name with its schema, quoted.
func qualified(o engine.Object) string {
	schema := o.Schema
	if schema == "" {
		schema = defaultSchema
	}
	return quoteIdent(schema) + "." + quoteIdent(o.Name)
}

var integerType = regexp.MustCompile(`^(smallint|integer|bigint)$`)

// isInteger reports whether a column type, as format_type writes it, is an
// integer type.
func isInteger(columnType string) bool { return integerType.MatchString(columnType) }

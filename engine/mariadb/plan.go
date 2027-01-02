package mariadb

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
)

// The phases of a MariaDB move, in the order they run. Triggers come after
// the rows so they do not fire while rows load, and views come last
// because they may call routines.
const (
	PhaseClear  engine.Phase = "clear"
	PhaseSchema engine.Phase = "schema"
	PhaseFirst  engine.Phase = "data-first"
	PhaseData   engine.Phase = "data"
	// PhaseSequences sets the sequences, once every row has been read: one
	// read earlier could give out again what a row already has.
	PhaseSequences engine.Phase = "sequences"
	PhaseTriggers  engine.Phase = "triggers"
	PhaseRoutines  engine.Phase = "routines"
	PhaseEvents    engine.Phase = "events"
	PhaseViews     engine.Phase = "views"
	// PhaseSnapshot is the one phase of a move read as a snapshot.
	PhaseSnapshot engine.Phase = "snapshot"
)

// NoticeFunctionsMissing is the code of a plan's notice that views move
// without routines and call stored functions, which must already be at the
// destination.
const NoticeFunctionsMissing = "functions-missing"

// The codes of notices about what a dump does not carry.
const (
	// NoticeFloatRounded: the dump tool writes a FLOAT with six digits.
	NoticeFloatRounded = "float-rounded"
	// NoticeHistoryLeft: of a system-versioned table only the current rows
	// move.
	NoticeHistoryLeft = "history-left"
)

// The plan files the passwords of the tools go in.
const (
	sourceOptionFile      = "source.cnf"
	destinationOptionFile = "destination.cnf"
)

// planner is the MariaDB planner. It is pure.
type planner struct{}

var _ engine.Planner = planner{}

// connection returns the arguments that connect a client program to
// access. They come first on its command line, as an option file's
// argument has to.
//
// A program logging in itself reads one option file, written for it into
// files under name, and none of the user's, so a ~/.my.cnf cannot change
// what a move does. The password goes there and never into MYSQL_PWD:
// given only the variable, current clients take the login for one without
// a password and stop verifying TLS. The file also settles TLS: it is used
// when the server offers it, without verifying the certificate, because a
// client that insists on verifying cannot reach a server that has none
// (the loose- prefix lets a client that does not know the option ignore
// it).
//
// A program on a socket that is logged in already reads no option file at
// all, and asks for no TLS: the socket is local, any user will do and there
// is no password. TLS to the server is whoever's serves the socket.
func connection(access engine.ToolAccess, name string, files map[string]string) ([]string, error) {
	var args []string
	if access.Login.Preauthenticated {
		args = []string{"--no-defaults", "--skip-ssl"}
	} else {
		options := "[client]\nloose-ssl-verify-server-cert=OFF\n"
		if access.Login.Password != "" {
			options += "password=\"" + optionEscaper.Replace(access.Login.Password) + "\"\n"
		}
		files[name] = options
		args = []string{"--defaults-file=" + engine.FileRef(name)}
	}
	switch {
	case access.Path != "":
		return nil, errors.New("mariadb: a MariaDB database is on a server, not in a file")
	case access.Socket != "":
		args = append(args, "--protocol=socket", "--socket="+access.Socket)
	case access.Host != "":
		port := access.Port
		if port == 0 {
			port = DefaultPort
		}
		args = append(args, "--protocol=tcp", "--host="+access.Host, "--port="+strconv.Itoa(port))
	default:
		return nil, errors.New("mariadb: the tools were given nowhere to connect")
	}
	if access.Login.User != "" {
		args = append(args, "--user="+access.Login.User)
	}
	return append(args, "--default-character-set=utf8mb4"), nil
}

// optionEscaper writes a value for a double-quoted option in an option
// file.
var optionEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)

// Loader plans the load into dst. --comments: without it the client takes
// the comments out of a routine's or trigger's body before the server sees
// them. --binary-mode turns off the client's own commands, and --local-infile=0
// LOAD DATA LOCAL, which would send files of this machine to the server.
func (planner) Loader(dst engine.ToolAccess) (*engine.Loader, error) {
	if dst.Database == "" {
		return nil, errors.New("mariadb: the destination names no database")
	}
	loader := &engine.Loader{Files: map[string]string{}}
	args, err := connection(dst, destinationOptionFile, loader.Files)
	if err != nil {
		return nil, err
	}
	args = append(args, "--binary-mode", "--local-infile=0", "--comments", "--max-allowed-packet=1G")
	call := func(more ...string) engine.ToolCall {
		return engine.ToolCall{Tool: LoadTool, Aliases: loadAliases, Args: append(slices.Clone(args), more...)}
	}
	loader.Call = call("--", dst.Database)
	// A connection that is lost is not made again: the new one would not have
	// the settings the dump began with.
	onward := call("--force", "--skip-reconnect", "--", dst.Database)
	loader.Onward, loader.Refused = &onward, refused
	return loader, nil
}

var (
	// errorStart begins an error of the client or of the server.
	errorStart = regexp.MustCompile(`^ERROR\b.*?: `)
	// serverErrorStart is the server's, with its number and state, which the
	// text of a statement does not have.
	serverErrorStart = regexp.MustCompile(`^ERROR \d+ \(\w{5}\)`)
	// madeObject finds what a statement makes or drops, in its first lines. A
	// view's or trigger's may be in pieces, in versioned comments, and a
	// trigger's is as it was typed, its name not always quoted.
	madeObject = regexp.MustCompile("^(?:/\\*!\\d+ +)?(?:CREATE|DROP)\\b[^;]*?\\b(PROCEDURE|FUNCTION|PACKAGE BODY|PACKAGE|TRIGGER|EVENT|VIEW) +(?:IF EXISTS +)?(?:" + objectName + "\\.)?(" + objectName + ")")
)

const objectName = "(?:`(?:[^`]|``)+`|\"(?:[^\"]|\"\")+\"|[\\w$]+)"

// quoteRule is the line the client puts before and after a statement it
// quotes.
const quoteRule = "--------------"

// refused reports whether the client said of any statement that it failed.
func refused(stderr string) bool {
	for line := range strings.SplitSeq(stderr, "\n") {
		if errorStart.MatchString(line) || serverErrorStart.MatchString(line) {
			return true
		}
	}
	return false
}

// ReduceError keeps the client's errors and drops the statement it quotes
// before each, which may hold rows. Of a statement that makes a routine, a
// trigger, an event or a view it keeps the name.
func (planner) ReduceError(stderr string) string {
	var kept []string
	var quote strings.Builder
	quoting, inError := false, false
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case serverErrorStart.MatchString(line), !quoting && errorStart.MatchString(line):
			if m := madeObject.FindStringSubmatch(quote.String()); m != nil {
				line = strings.ToLower(m[1]) + " " + unquoteIdent(m[2]) + ": " + line
			}
			kept = append(kept, line)
			quote.Reset()
			quoting, inError = false, true
		case line == quoteRule:
			quoting, inError = !quoting, false
		case quoting:
			quote.WriteString(line + "\n")
		case inError && line != "":
			kept[len(kept)-1] += " " + line
		}
	}
	if len(kept) == 0 {
		// Not the client's usual form; better its two ends than nothing.
		return enginekit.Excerpt(stderr)
	}
	return strings.Join(kept, "; ")
}

// plan is the making of one dump plan.
type plan struct {
	spec  engine.Spec
	facts Facts
	out   *engine.DumpPlan
	conn  []string
	db    string
	// definers and sequences change what defines views, triggers, routines
	// and events, and what defines tables, and views what defines views. Nil
	// changes nothing.
	definers, sequences, views lineRewrite
}

// Dump plans reading spec from the source src reaches. facts are what the
// source's session gathered for spec (Facts); nil is a source about which
// nothing more is known.
func (planner) Dump(spec engine.Spec, facts engine.Facts, src engine.ToolAccess) (*engine.DumpPlan, error) {
	if src.Database == "" {
		return nil, errors.New("mariadb: the source names no database")
	}
	known, err := enginekit.ReadFacts[Facts](engine.MariaDB, facts)
	if err != nil {
		return nil, err
	}
	if err := enginekit.CheckFilters(spec, filterSyntax); err != nil {
		return nil, err
	}
	// A column can take its values from a sequence, which has to be there
	// first.
	spec.Tables = slices.Clone(spec.Tables)
	slices.SortStableFunc(spec.Tables, func(a, b engine.TableWork) int {
		return cmp.Compare(known.order(a.Table), known.order(b.Table))
	})
	p := &plan{spec: spec, facts: known, out: &engine.DumpPlan{Files: map[string]string{}}, db: src.Database}
	p.views = localViews(src.Database)
	if p.conn, err = connection(src, sourceOptionFile, p.out.Files); err != nil {
		return nil, err
	}
	if !spec.KeepDefiner {
		p.definers = stripDefiner
	}
	if known.NamesSequences {
		p.sequences = localSequences(src.Database)
	}
	switch read := spec.Read.(type) {
	case engine.Snapshot:
		err = p.snapshot()
	case nil:
		err = p.perTable(engine.PerTable{})
	case engine.PerTable:
		err = p.perTable(read)
	default:
		err = fmt.Errorf("mariadb: unknown read %T", spec.Read)
	}
	if err != nil {
		return nil, err
	}
	p.notices()
	return p.out, nil
}

// dump returns a run of the dump tool. --skip-opt turns the tool's group of
// defaults off (dropping and locking tables among them), so that every
// behaviour in effect is one named here or by the caller. A few defaults
// are outside that group, and a step that cares names them too
// (--no-autocommit, --triggers).
func (p *plan) dump(options []string, objects ...string) engine.ToolCall {
	args := append([]string{}, p.conn...)
	args = append(args, "--skip-opt", "--skip-comments", "--skip-dump-date", "--no-tablespaces", "--set-charset", "--tz-utc")
	args = append(args, options...)
	args = append(args, "--", p.db)
	args = append(args, objects...)
	return engine.ToolCall{Tool: DumpTool, Aliases: dumpAliases, Args: args}
}

func (p *plan) add(step engine.Step) { p.out.Steps = append(p.out.Steps, step) }

func tableCover(table engine.Table) engine.Coverage {
	return engine.Coverage{Kind: engine.CoverTable, Table: table.Object}
}

// clearSQL empties tables before rows that replace theirs are loaded. A
// table that keeps its history cannot be truncated. One with a counter is
// given the source's, which may be ahead of the rows, as the last ones were
// deleted: a value it gave out is not given out again. That takes a privilege
// emptying does not, and emptying cannot be undone, so every counter is set
// once before anything is emptied: a login that may not fails with its rows
// still there.
func (p *plan) clearSQL(tables ...engine.TableWork) string {
	var sb strings.Builder
	sb.WriteString("SET FOREIGN_KEY_CHECKS=0;\n")
	counter := func(name string) {
		if next := p.facts.Counters[name]; next > 1 && !p.facts.Versioned[name] {
			sb.WriteString("ALTER TABLE " + quoteIdent(name) + " AUTO_INCREMENT=" + strconv.FormatUint(next, 10) + ";\n")
		}
	}
	for _, work := range tables {
		counter(work.Table.Name)
	}
	for _, work := range tables {
		name := work.Table.Name
		switch {
		case p.facts.Sequences[name]:
		case p.facts.Versioned[name]:
			sb.WriteString("DELETE FROM " + quoteIdent(name) + ";\n")
		default:
			sb.WriteString("TRUNCATE TABLE " + quoteIdent(name) + ";\n")
			counter(name)
		}
	}
	return sb.String()
}

// sequenceValues plans giving the destination's sequences the source's
// values, which move with no rows. A sequence is never set back.
func (p *plan) sequenceValues() {
	for _, work := range p.spec.Tables {
		if p.facts.Sequences[work.Table.Name] {
			p.add(engine.Step{
				Phase: PhaseSequences, Covers: tableCover(work.Table), Parallel: true, Last: true, Rewrite: eachLine(keepSetval),
				Dump: p.dump([]string{"--no-data", "--skip-triggers"}, work.Table.Name),
			})
		}
	}
}

// perTable plans a move as steps of their own per phase and table.
func (p *plan) perTable(read engine.PerTable) error {
	spec := p.spec
	if spec.Content == engine.ContentDataReplace {
		for _, work := range spec.Tables {
			if !p.facts.Sequences[work.Table.Name] {
				p.add(engine.Step{Phase: PhaseClear, Covers: tableCover(work.Table), Prologue: p.clearSQL(work)})
			}
		}
	}
	if spec.Content.Structure() {
		for _, work := range spec.Tables {
			p.add(engine.Step{
				Phase: PhaseSchema, Covers: tableCover(work.Table), Rewrite: eachLine(p.sequences),
				Dump: p.dump([]string{"--no-data", "--skip-triggers", "--create-options", "--add-drop-table"}, work.Table.Name),
			})
		}
	}
	if spec.Content.Data() {
		// The first chunk of a split table loads before its others: a server
		// that finds a table empty when rows arrive (and the dump turns
		// unique and foreign key checks off) loads it in bulk under a lock on
		// the whole table, and chunks that all find it empty deadlock each
		// other. After the first chunk it is not empty. First chunks of
		// different tables do not meet, and load beside each other.
		var first, rest []engine.Step
		for _, work := range spec.Tables {
			if p.facts.Sequences[work.Table.Name] {
				continue
			}
			for _, step := range p.data(read, work) {
				if step.Chunk == 1 {
					step.Phase = PhaseFirst
					first = append(first, step)
				} else {
					rest = append(rest, step)
				}
			}
		}
		p.out.Steps = append(append(p.out.Steps, first...), rest...)
		p.sequenceValues()
	}

	// One step per table with triggers, however many it has: the dump tool
	// writes a table's triggers all together.
	for _, table := range enginekit.TriggerTables(spec.Triggers) {
		p.add(engine.Step{
			Phase: PhaseTriggers, Covers: engine.Coverage{Kind: engine.CoverTriggers, Table: table}, Rewrite: eachLine(p.definers),
			Dump: p.dump([]string{"--no-create-info", "--no-data", "--triggers", "--add-drop-trigger"}, table.Name),
		})
	}

	// Routines and events can only be dumped all together, and their DROP
	// statements are written only with --add-drop-table. With no table
	// named nothing else is written: views are part of the create-info. Older
	// releases of the tool read the columns of every view all the same, which
	// fails on one that no longer works, so they are named to be left alone.
	alone := make([]string, len(p.facts.Views))
	for i, view := range p.facts.Views {
		alone[i] = "--ignore-table=" + p.db + "." + view
	}
	if len(spec.Routines) > 0 {
		p.add(engine.Step{
			Phase: PhaseRoutines, Covers: engine.Coverage{Kind: engine.CoverRoutines}, Rewrite: eachLine(p.definers),
			Dump: p.dump(append([]string{"--routines", "--no-create-info", "--no-data", "--skip-triggers", "--add-drop-table"}, alone...)),
		})
	}
	if len(spec.Events) > 0 {
		p.add(engine.Step{
			Phase: PhaseEvents, Covers: engine.Coverage{Kind: engine.CoverEvents}, Rewrite: eachLine(p.definers),
			Dump: p.dump(append([]string{"--events", "--no-create-info", "--no-data", "--skip-triggers", "--add-drop-table"}, alone...)),
		})
	}
	// One step for every view: the dump first creates a stand-in for each,
	// so views that use each other load in any order.
	if len(spec.Views) > 0 {
		p.add(engine.Step{
			Phase: PhaseViews, Covers: engine.Coverage{Kind: engine.CoverViews}, Rewrite: eachLine(p.definers, p.views),
			Dump:    p.dump([]string{"--no-data", "--skip-triggers", "--add-drop-table"}, objectNames(spec.Views)...),
			Cleanup: dropStandIns(spec.Views),
		})
	}
	return nil
}

// data plans the rows of one table: one step, or one per range of its
// primary key when the facts give the range.
func (p *plan) data(read engine.PerTable, work engine.TableWork) []engine.Step {
	table := work.Table
	options := []string{"--quick", "--extended-insert", "--complete-insert", "--hex-blob"}
	if read.Lock {
		options = append(options, "--lock-tables")
	} else {
		options = append(options, "--single-transaction")
	}
	options = append(options, "--no-create-info", "--skip-triggers")

	var ranges []string
	if key, ok := chunkKey(p.spec, work); ok {
		if r, found := p.facts.Ranges[table.String()]; found {
			ranges = enginekit.SplitRange(quoteIdent(key), r.Low, r.High, table.Rows, read.ChunkRows)
		}
	}
	step := func(chunk int, bounds string, estimate int64) engine.Step {
		opts := append([]string{}, options...)
		if chunk == 0 {
			// The table's rows in one transaction. Chunks load into one
			// table, and each holding a transaction open over it deadlocks
			// them: loading into an empty table locks the whole of it.
			opts = append(opts, "--no-autocommit")
		} else {
			// Each statement its own transaction. The tool wraps a table in
			// one by default, outside --skip-opt.
			opts = append(opts, "--skip-no-autocommit")
		}
		if where := whereClause(table, work.Filter, bounds); where != "" {
			opts = append(opts, "--where="+where)
		}
		return engine.Step{
			Phase: PhaseData, Covers: tableCover(table), Chunk: chunk, Parallel: true,
			Dump: p.dump(opts, table.Name), Estimate: estimate,
		}
	}
	if len(ranges) < 2 {
		return []engine.Step{step(0, "", table.Bytes)}
	}
	out := make([]engine.Step, len(ranges))
	for i, bounds := range ranges {
		out[i] = step(i+1, bounds, table.Bytes/int64(len(ranges)))
	}
	return out
}

// snapshot plans a move as one dump in one transaction.
func (p *plan) snapshot() error {
	spec := p.spec
	objects := make([]string, 0, len(spec.Tables)+len(spec.Views))
	var bytes int64
	for _, work := range spec.Tables {
		if !work.Filter.IsZero() {
			return fmt.Errorf("mariadb: rows cannot be filtered in a snapshot (table %s): one dump reads every table the same way", work.Table.Name)
		}
		objects = append(objects, work.Table.Name)
		bytes += work.Table.Bytes
	}
	if len(objects) == 0 && len(spec.Views) > 0 {
		// Views alone would be read as no table named: the whole database.
		return errors.New("mariadb: a snapshot needs at least one table")
	}
	objects = append(objects, objectNames(spec.Views)...)

	options := []string{"--single-transaction", "--quick", "--extended-insert", "--complete-insert", "--hex-blob", "--no-autocommit"}
	switch {
	case len(objects) == 0:
		// Triggers, routines or events, and no table. Naming no table
		// would dump them all, and with --triggers the triggers of every
		// table, so the tables of the triggers asked for are named, and
		// only their triggers written.
		objects = objectNames(enginekit.TriggerTables(spec.Triggers))
		options = append(options, "--no-create-info", "--no-data")
	default:
		if spec.Content.Structure() {
			options = append(options, "--create-options", "--add-drop-table")
		} else {
			options = append(options, "--no-create-info")
		}
		if !spec.Content.Data() {
			options = append(options, "--no-data")
		}
	}
	if len(spec.Triggers) > 0 {
		options = append(options, "--triggers", "--add-drop-trigger")
	} else {
		options = append(options, "--skip-triggers")
	}
	if len(spec.Routines) > 0 {
		options = append(options, "--routines")
	}
	if len(spec.Events) > 0 {
		options = append(options, "--events")
	}

	step := engine.Step{
		Phase: PhaseSnapshot, Covers: engine.Coverage{Kind: engine.CoverAll}, Rewrite: eachLine(p.sequences, p.definers, p.views),
		Dump: p.dump(options, objects...), Estimate: bytes, Cleanup: dropStandIns(spec.Views),
	}
	if spec.Content == engine.ContentDataReplace {
		step.Prologue = p.clearSQL(spec.Tables...)
	}
	p.add(step)
	if !spec.Content.Structure() {
		p.sequenceValues()
	}
	return nil
}

// notices says what the facts tell about the plan.
func (p *plan) notices() {
	spec := p.spec
	for _, work := range spec.Tables {
		if why, ok := p.facts.Unsplit[work.Table.String()]; ok {
			p.out.Notices = append(p.out.Notices, engine.Notice{
				Code: engine.NoticeNotChunked, Subject: work.Table.String(),
				Text: fmt.Sprintf("%s is not split into chunks and moves in one piece: %s", work.Table.String(), why),
			})
		}
	}
	if spec.Content.Data() {
		var floats, versioned []string
		for _, work := range spec.Tables {
			if slices.ContainsFunc(work.Table.Columns, func(c engine.Column) bool { return isFloat(c.Type) }) {
				floats = append(floats, work.Table.Name)
			}
			if p.facts.Versioned[work.Table.Name] {
				versioned = append(versioned, work.Table.Name)
			}
		}
		if list := strings.Join(floats, ", "); list != "" {
			p.out.Notices = append(p.out.Notices, engine.Notice{Code: NoticeFloatRounded, Subject: list,
				Text: "the dump tool writes FLOAT values with six digits, so longer ones are rounded in: " + list})
		}
		if list := strings.Join(versioned, ", "); list != "" {
			p.out.Notices = append(p.out.Notices, engine.Notice{Code: NoticeHistoryLeft, Subject: list,
				Text: "only the current rows of system-versioned tables move, and not their history: " + list})
		}
	}
	if len(spec.Routines) == 0 && len(p.facts.ViewFunctions) > 0 {
		var views, functions []string
		used := map[string]bool{}
		for _, view := range spec.Views {
			calls := p.facts.ViewFunctions[view.Name]
			if len(calls) == 0 {
				continue
			}
			views = append(views, view.Name)
			for _, function := range calls {
				if !used[function] {
					used[function] = true
					functions = append(functions, function)
				}
			}
		}
		if len(views) > 0 {
			p.out.Notices = append(p.out.Notices, engine.Notice{
				Code: NoticeFunctionsMissing,
				Text: fmt.Sprintf("routines are not part of this move, and these views call stored functions (%s) that must already be at the destination: %s",
					strings.Join(functions, ", "), strings.Join(views, ", ")),
			})
		}
	}
	if !spec.Content.Structure() && len(p.facts.TriggerTables) > 0 {
		p.out.Notices = append(p.out.Notices, engine.Notice{
			Code: engine.NoticeTriggersFire,
			Text: fmt.Sprintf("only rows move, so the destination's own triggers fire as they load; the source has triggers on: %s",
				strings.Join(p.facts.TriggerTables, ", ")),
		})
	}
}

// standIn matches the definition of the view a dump creates in place of
// each real one before it creates any: a constant for every column.
const standIn = "^select (1|NULL) AS `[^`]+`( *, *(1|NULL) AS `[^`]+`)*$"

// dropStandIns is the SQL that drops the views of a dump that are still
// stand-ins. A view load that stops part way leaves them: views that exist
// and return a row of constants. A missing view is the honest result.
func dropStandIns(views []engine.Object) string {
	var sb strings.Builder
	for _, view := range views {
		drop := "DROP VIEW IF EXISTS " + quoteIdent(view.Name)
		sb.WriteString("SET @siphon_cleanup = IF((SELECT COUNT(*) FROM information_schema.VIEWS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = " +
			quoteString(view.Name) + " AND VIEW_DEFINITION RLIKE " + quoteString(standIn) + ") > 0, " + quoteString(drop) + ", 'DO 0');\n")
		sb.WriteString("PREPARE siphon_cleanup FROM @siphon_cleanup;\nEXECUTE siphon_cleanup;\nDEALLOCATE PREPARE siphon_cleanup;\n")
	}
	return sb.String()
}

// whereClause renders a row filter, and a chunk's bounds, as the text of
// the dump tool's --where. It is empty when every row is kept.
//
// Times are written in UTC. The dump runs with the session's time zone at
// UTC (--tz-utc), so TIMESTAMP columns compare exactly; DATETIME columns
// have no zone and are compared as written.
func whereClause(table engine.Table, filter engine.RowFilter, bounds string) string {
	conditions, tail := enginekit.Render(filter, table, bounds, filterSyntax)
	where := strings.Join(conditions, " AND ")
	// The tool appends this text to "SELECT ... WHERE", so an ORDER BY and
	// LIMIT ride along after the condition, which then has to be there.
	if where == "" && tail != "" {
		where = "1=1"
	}
	return where + tail
}

var filterSyntax = enginekit.FilterSyntax{
	QuoteIdent:  quoteIdent,
	IsInteger:   isInteger,
	TimeLiteral: func(t time.Time) string { return "'" + t.UTC().Format("2006-01-02 15:04:05") + "'" },
	Quotes:      "'\"`",
	// It starts a comment.
	Refused: "#",
}

func objectNames(objects []engine.Object) []string {
	names := make([]string, len(objects))
	for i, object := range objects {
		names[i] = object.Name
	}
	return names
}

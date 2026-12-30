package sqlite

import (
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

var (
	source      = engine.ToolAccess{Path: "/data/src.db"}
	destination = engine.ToolAccess{Path: "-odd.db"}

	orders = engine.Table{
		Object: engine.Object{Name: "orders"}, Rows: 400, Bytes: 8192, PrimaryKey: []string{"id"},
		Columns: []engine.Column{{Name: "id", Type: "INTEGER"}, {Name: "created_at", Type: "TEXT"}, {Name: "stamp", Type: "BIGINT"}},
	}
	odd = engine.Table{Object: engine.Object{Name: `it's "odd"`}}

	known = Facts{Indexed: map[string]bool{"orders": true}, Sequenced: map[string]bool{}, Triggered: map[string]bool{}, Virtual: map[string]bool{}}
)

func dump(t *testing.T, spec engine.Spec, facts engine.Facts) *engine.DumpPlan {
	t.Helper()
	plan, err := planner{}.Dump(spec, facts, source)
	require.NoError(t, err)
	return plan
}

func names(plan *engine.DumpPlan) []string {
	var out []string
	for _, step := range plan.Steps {
		out = append(out, strings.TrimSpace(string(step.Phase)+" "+step.Covers.Table.String()))
	}
	return out
}

var (
	opening = []string{"-init", "{file:sqlite3-init}", "-safe", "-readonly", "-batch", "-bail", "/data/src.db",
		".timeout 10000", ".headers off", ".mode list",
		"SELECT 'PRAGMA foreign_keys=OFF;';", "SELECT 'BEGIN;';"}
	closing = "SELECT 'COMMIT;';"
)

func script(body ...string) []string {
	return append(append(append([]string{}, opening...), body...), closing)
}

func TestDump_PhasesAndCommands(t *testing.T) {
	t.Parallel()
	p := dump(t, engine.Spec{
		Tables: []engine.TableWork{{Table: orders}, {Table: odd}},
		Triggers: []engine.Trigger{
			{Object: engine.Object{Name: "trg_a"}, Table: engine.Object{Name: "orders"}},
			{Object: engine.Object{Name: "trg_b"}, Table: engine.Object{Name: "orders"}},
			{Object: engine.Object{Name: "trg_v"}, Table: engine.Object{Name: "order_totals"}},
		},
		Views: []engine.Object{{Name: "order_totals"}},
	}, nil)
	require.Equal(t, []string{
		"schema orders", `schema it's "odd"`,
		"data orders", `data it's "odd"`,
		"indexes orders", `indexes it's "odd"`,
		"views", "triggers orders", "triggers order_totals",
	}, names(p))
	for _, step := range p.Steps {
		require.False(t, step.Parallel, "a file has one writer")
		require.Zero(t, step.Chunk)
		require.Equal(t, Tool, step.Dump.Tool)
		require.Empty(t, step.Dump.Env)
		require.Nil(t, step.Rewrite)
		require.Empty(t, step.Cleanup)
	}
	require.Equal(t, map[string]string{"sqlite3-init": ""}, p.Files, "the user's ~/.sqliterc is not read")
	require.Empty(t, p.Notices)

	require.Equal(t, engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "orders"}}, p.Steps[0].Covers)
	require.Equal(t, script(
		`SELECT 'DROP TABLE IF EXISTS "orders";';`,
		`SELECT replace(sql, char(13), '') || ';' FROM sqlite_master WHERE sql IS NOT NULL AND type = 'table' AND name = 'orders' ORDER BY rowid;`,
	), p.Steps[0].Dump.Args)
	require.Equal(t, script(
		".headers on", `.mode insert "orders"`,
		`SELECT "id", "created_at", "stamp" FROM "orders";`,
		".headers off", ".mode list",
	), p.Steps[2].Dump.Args)
	require.EqualValues(t, 8192, p.Steps[2].Estimate)
	// A name is quoted three ways: as an identifier, as text, and for the shell.
	require.Equal(t, script(
		".headers on", `.mode insert "it's \"odd\""`,
		`SELECT * FROM "it's ""odd""";`,
		".headers off", ".mode list",
	), p.Steps[3].Dump.Args)
	require.Contains(t, p.Steps[1].Dump.Args, `SELECT 'DROP TABLE IF EXISTS "it''s ""odd""";';`)
	require.Contains(t, p.Steps[1].Dump.Args,
		`SELECT replace(sql, char(13), '') || ';' FROM sqlite_master WHERE sql IS NOT NULL AND type = 'table' AND name = 'it''s "odd"' ORDER BY rowid;`)
	require.Equal(t, script(
		`SELECT replace(sql, char(13), '') || ';' FROM sqlite_master WHERE sql IS NOT NULL AND type = 'index' AND tbl_name = 'orders' ORDER BY rowid;`,
	), p.Steps[4].Dump.Args)

	require.Equal(t, engine.Coverage{Kind: engine.CoverViews}, p.Steps[6].Covers)
	require.Equal(t, script(
		`SELECT 'DROP VIEW IF EXISTS "order_totals";';`,
		`SELECT replace(sql, char(13), '') || ';' FROM sqlite_master WHERE sql IS NOT NULL AND type = 'view' AND name IN ('order_totals') ORDER BY rowid;`,
	), p.Steps[6].Dump.Args)
	require.Equal(t, engine.Coverage{Kind: engine.CoverTriggers, Table: engine.Object{Name: "orders"}}, p.Steps[7].Covers)
	require.Equal(t, script(
		`SELECT 'DROP TRIGGER IF EXISTS "trg_a";';`, `SELECT 'DROP TRIGGER IF EXISTS "trg_b";';`,
		`SELECT replace(sql, char(13), '') || ';' FROM sqlite_master WHERE sql IS NOT NULL AND type = 'trigger' AND name IN ('trg_a', 'trg_b') ORDER BY rowid;`,
	), p.Steps[7].Dump.Args)
}

func TestDump_Facts(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{Tables: []engine.TableWork{{Table: orders}, {Table: odd}}}

	// Only tables with indexes of their own get an indexes step.
	p := dump(t, spec, known)
	require.Equal(t, []string{"schema orders", `schema it's "odd"`, "data orders", `data it's "odd"`, "indexes orders"}, names(p))

	// An AUTOINCREMENT counter moves with the rows, never backwards.
	facts := known
	facts.Sequenced = map[string]bool{"orders": true}
	p = dump(t, spec, facts)
	data := p.Steps[2].Dump.Args
	require.Equal(t, ".mode list", data[len(data)-3])
	require.Equal(t,
		`SELECT 'UPDATE sqlite_sequence SET seq = max(seq, ' || seq || ') WHERE name = ' || quote(name) || ';' || char(10) || `+
			`'INSERT INTO sqlite_sequence(name, seq) SELECT ' || quote(name) || ', ' || seq || `+
			`' WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = ' || quote(name) || ');' `+
			`FROM sqlite_sequence WHERE name = 'orders';`,
		data[len(data)-2])
	require.NotContains(t, strings.Join(p.Steps[3].Dump.Args, "\n"), "sqlite_sequence")
}

func TestDump_Notices(t *testing.T) {
	t.Parallel()
	facts := known
	facts.Triggered = map[string]bool{"orders": true}
	facts.Virtual = map[string]bool{"docs": true}
	tables := []engine.TableWork{
		{Table: orders}, {Table: engine.Table{Object: engine.Object{Name: "docs"}}},
		{Table: engine.Table{Object: engine.Object{Name: "docs_data"}}}, {Table: engine.Table{Object: engine.Object{Name: "docsx"}}},
	}

	p := dump(t, engine.Spec{Tables: tables, Content: engine.ContentDataAppend}, facts)
	require.Len(t, p.Notices, 2)
	require.Equal(t, engine.NoticeTriggersFire, p.Notices[0].Code)
	require.Equal(t, "orders", p.Notices[0].Subject)
	require.Equal(t, NoticeVirtualTables, p.Notices[1].Code)
	require.Equal(t, "docs, docs_data", p.Notices[1].Subject)

	// With structure the triggers come after the rows.
	p = dump(t, engine.Spec{Tables: tables}, facts)
	require.Len(t, p.Notices, 1)
	require.Equal(t, NoticeVirtualTables, p.Notices[0].Code)
}

func TestDump_DataOnly(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{Tables: []engine.TableWork{{Table: orders}}, Content: engine.ContentDataReplace}
	p := dump(t, spec, known)
	require.Equal(t, []string{"clear orders", "data orders"}, names(p))
	// A clear reads nothing: it is what it sends to the load.
	require.Empty(t, p.Steps[0].Dump.Tool)
	require.Equal(t, "PRAGMA foreign_keys=OFF;\nDELETE FROM \"orders\";\n", p.Steps[0].Prologue)
	require.Equal(t, engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "orders"}}, p.Steps[0].Covers)

	spec.Content = engine.ContentDataAppend
	require.Equal(t, []string{"data orders"}, names(dump(t, spec, known)))

	spec.Content = engine.ContentStructure
	require.Equal(t, []string{"schema orders", "indexes orders"}, names(dump(t, spec, known)))
}

func TestDump_OnlyViewsAndTriggers(t *testing.T) {
	t.Parallel()
	p := dump(t, engine.Spec{
		Views:    []engine.Object{{Name: "a"}, {Name: "b"}},
		Triggers: []engine.Trigger{{Object: engine.Object{Name: "t"}, Table: engine.Object{Name: "orders"}}},
	}, known)
	require.Equal(t, []string{"views", "triggers orders"}, names(p))
}

func TestDump_Snapshot(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{
		Tables: []engine.TableWork{{Table: orders}}, Views: []engine.Object{{Name: "order_totals"}},
		Read: engine.Snapshot{},
	}
	p := dump(t, spec, nil)
	require.Equal(t, []string{"snapshot"}, names(p))
	step := p.Steps[0]
	require.Equal(t, engine.Coverage{Kind: engine.CoverAll}, step.Covers)
	require.EqualValues(t, 8192, step.Estimate)
	args := step.Dump.Args
	// One read transaction on the source, one write transaction printed.
	require.Equal(t, "BEGIN;", args[len(opening)])
	text := strings.Join(args, "\n")
	require.Equal(t, 1, strings.Count(text, "SELECT 'BEGIN;';"))
	require.Equal(t, 1, strings.Count(text, "SELECT 'COMMIT;';"))
	for _, piece := range []string{`DROP TABLE IF EXISTS "orders"`, `.mode insert "orders"`, "type = 'index'", `DROP VIEW IF EXISTS "order_totals"`} {
		require.Contains(t, text, piece)
	}

	// Rows replaced are cleared inside the transaction.
	spec.Content = engine.ContentDataReplace
	p = dump(t, spec, nil)
	require.Empty(t, p.Steps[0].Prologue)
	require.Contains(t, p.Steps[0].Dump.Args, `SELECT 'DELETE FROM "orders";';`)

	spec.Tables[0].Filter = engine.RowFilter{Limit: 5}
	_, err := planner{}.Dump(spec, nil, source)
	require.ErrorContains(t, err, "cannot filter rows")

	_, err = planner{}.Dump(engine.Spec{Read: engine.Snapshot{}}, nil, source)
	require.ErrorContains(t, err, "nothing is selected")
}

func TestDump_Refusals(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{Tables: []engine.TableWork{{Table: orders}}}
	_, err := planner{}.Dump(spec, nil, engine.ToolAccess{Socket: "/tmp/x.sock"})
	require.ErrorContains(t, err, "not a database file")

	spec.Read = engine.PerTable{Lock: true}
	_, err = planner{}.Dump(spec, nil, source)
	require.ErrorIs(t, err, engine.ErrUnsupported)
	spec.Read = engine.PerTable{ChunkRows: 10}
	_, err = planner{}.Dump(spec, nil, source)
	require.ErrorIs(t, err, engine.ErrUnsupported)
}

func TestDump_Filters(t *testing.T) {
	t.Parallel()
	since := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
	p := dump(t, engine.Spec{
		Tables:  []engine.TableWork{{Table: orders, Filter: engine.RowFilter{TimeColumn: "created_at", Since: since, Limit: 100}}},
		Content: engine.ContentDataAppend,
	}, known)
	require.Contains(t, p.Steps[0].Dump.Args,
		`SELECT "id", "created_at", "stamp" FROM "orders" WHERE "created_at" >= '2025-12-01 00:00:00' ORDER BY "created_at" DESC LIMIT 100;`)
}

func TestLoader(t *testing.T) {
	t.Parallel()
	l, err := planner{}.Loader(engine.ToolAccess{Path: "/data/dst.db"})
	require.NoError(t, err)
	require.Equal(t, engine.ToolCall{Tool: "sqlite3", Args: []string{
		"-init", "{file:sqlite3-init}", "-safe", "-batch", "-bail", "-cmd", ".timeout 10000", "/data/dst.db",
	}}, l.Call)
	require.Equal(t, map[string]string{"sqlite3-init": ""}, l.Files)
	require.Empty(t, l.Notices)

	// A path that looks like an option, or a URI, is not read as one.
	l, err = planner{}.Loader(destination)
	require.NoError(t, err)
	require.Equal(t, "./-odd.db", l.Call.Args[len(l.Call.Args)-1])
	l, err = planner{}.Loader(engine.ToolAccess{Path: "file:x.db?mode=ro"})
	require.NoError(t, err)
	require.Equal(t, "./file:x.db?mode=ro", l.Call.Args[len(l.Call.Args)-1])

	_, err = planner{}.Loader(engine.ToolAccess{Host: "db", Port: 1})
	require.ErrorContains(t, err, "not a database file")
}

func TestSelectTail(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 1, 8, 30, 0, 0, time.FixedZone("CST", -6*3600))
	require.Empty(t, selectTail(orders, engine.RowFilter{}))
	require.Equal(t, ` WHERE (total > 5) AND "created_at" >= '2026-12-01 14:30:00' ORDER BY "created_at" DESC LIMIT 10`,
		selectTail(orders, engine.RowFilter{Where: "total > 5", TimeColumn: "created_at", Since: since, Limit: 10}))
	// A column declared as an integer holds seconds.
	require.Equal(t, ` WHERE "stamp" < 1796135400`, selectTail(orders, engine.RowFilter{TimeColumn: "stamp", Until: since}))
	require.Equal(t, ` ORDER BY "id" DESC LIMIT 3`, selectTail(orders, engine.RowFilter{Limit: 3}))
}

func TestReduceError(t *testing.T) {
	t.Parallel()
	p := planner{}
	require.Equal(t, "Runtime error near line 3: UNIQUE constraint failed: customers.id (19)",
		p.ReduceError("Runtime error near line 3: UNIQUE constraint failed: customers.id (19)\n"))
	require.Equal(t, "Parse error near line 1: no such table: x",
		p.ReduceError("Parse error near line 1: no such table: x\n  insert into x values('ada@example.com');\n              ^--- error here\n"))
	require.Equal(t, "Error: in prepare, no such column: nope",
		p.ReduceError("Error: in prepare, no such column: nope\n  SELECT nope FROM orders WHERE email = 'ada@example.com';\n         ^--- error here\n"))
	require.Equal(t, "unable to open database file", p.ReduceError("unable to open database file\n"))
}

// Planning without the facts of the source could lose data, so facts it
// cannot read are an error.
func TestDump_ForeignFacts(t *testing.T) {
	t.Parallel()
	_, err := planner{}.Dump(engine.Spec{Tables: []engine.TableWork{{Table: orders}}}, "not facts", source)
	require.Error(t, err)
}

func TestCaps(t *testing.T) {
	t.Parallel()
	e := New()
	require.Equal(t, engine.SQLite, e.Kind())
	require.Equal(t, engine.Caps{Snapshot: true, CreateDatabase: true}, e.Caps())
	require.Empty(t, e.ToolSocket(5432))
	require.NotNil(t, e.Planner())
	require.Empty(t, e.CheckTool("3.40.0", "3.51.0"))
	require.Equal(t, []int{3, 51}, e.Series("3.51.2"))
}

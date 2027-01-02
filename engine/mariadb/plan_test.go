package mariadb

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
	"github.com/stretchr/testify/require"
)

var (
	testSrc = engine.ToolAccess{Host: "db1", Port: 3310, Database: "shop", Login: engine.Login{User: "app", Password: `p"a\ss`}}
	testDst = engine.ToolAccess{Socket: "/tmp/siphon-x/mysql.sock", Database: "copy", Login: engine.Login{User: "root"}}

	ordersTable = engine.Table{
		Object:     engine.Object{Name: "orders"},
		Rows:       400,
		Bytes:      4000,
		PrimaryKey: []string{"id"},
		Columns: []engine.Column{
			{Name: "id", Type: "int(10) unsigned"},
			{Name: "created_at", Type: "datetime"},
			{Name: "stamp", Type: "bigint(20)"},
		},
	}
	itemsTable = engine.Table{Object: engine.Object{Name: "order items"}, PrimaryKey: []string{"order_id", "line"}}
)

func fullSpec() engine.Spec {
	return engine.Spec{
		Tables:   []engine.TableWork{{Table: ordersTable}, {Table: itemsTable}},
		Triggers: []engine.Trigger{{Object: engine.Object{Name: "t1"}, Table: engine.Object{Name: "orders"}}, {Object: engine.Object{Name: "t2"}, Table: engine.Object{Name: "orders"}}},
		Views:    []engine.Object{{Name: "totals"}},
		Routines: []engine.Routine{{Object: engine.Object{Name: "f"}, Type: engine.Function}},
		Events:   []engine.Object{{Name: "nightly"}},
	}
}

func planFor(t *testing.T, spec engine.Spec, facts engine.Facts) *engine.DumpPlan {
	t.Helper()
	plan, err := planner{}.Dump(spec, facts, testSrc)
	require.NoError(t, err)
	return plan
}

func steps(plan *engine.DumpPlan, phase engine.Phase) []engine.Step {
	var out []engine.Step
	for _, s := range plan.Steps {
		if s.Phase == phase {
			out = append(out, s)
		}
	}
	return out
}

func phases(plan *engine.DumpPlan) []engine.Phase {
	var out []engine.Phase
	for _, s := range plan.Steps {
		if len(out) == 0 || out[len(out)-1] != s.Phase {
			out = append(out, s.Phase)
		}
	}
	return out
}

var srcConnection = []string{
	"--defaults-file=" + engine.FileRef("source.cnf"),
	"--protocol=tcp", "--host=db1", "--port=3310", "--user=app", "--default-character-set=utf8mb4",
}

var dumpBase = []string{"--skip-opt", "--skip-comments", "--skip-dump-date", "--no-tablespaces", "--set-charset", "--tz-utc"}

func dumpArgs(options []string, objects ...string) []string {
	args := append(append(append([]string{}, srcConnection...), dumpBase...), options...)
	return append(append(args, "--", "shop"), objects...)
}

func TestDump_PhasesAndCommands(t *testing.T) {
	t.Parallel()
	plan := planFor(t, fullSpec(), nil)

	require.Equal(t, []engine.Phase{PhaseSchema, PhaseData, PhaseTriggers, PhaseRoutines, PhaseEvents, PhaseViews}, phases(plan))
	for _, s := range plan.Steps {
		require.Equal(t, s.Phase == PhaseData, s.Parallel, "only data runs in parallel (%s)", s.Phase)
		require.Equal(t, DumpTool, s.Dump.Tool)
		require.Equal(t, []string{"mysqldump"}, s.Dump.Aliases)
		require.Empty(t, s.Dump.Env)
	}

	schema := steps(plan, PhaseSchema)
	require.Len(t, schema, 2)
	require.Equal(t, engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "orders"}}, schema[0].Covers)
	require.Equal(t, dumpArgs([]string{"--no-data", "--skip-triggers", "--create-options", "--add-drop-table"}, "orders"), schema[0].Dump.Args)
	require.Nil(t, schema[0].Rewrite, "a table's definition has no definer")
	require.Equal(t, "order items", schema[1].Covers.Table.Name)

	data := steps(plan, PhaseData)
	require.Len(t, data, 2)
	require.Equal(t, dumpArgs([]string{
		"--quick", "--extended-insert", "--complete-insert", "--hex-blob", "--single-transaction",
		"--no-create-info", "--skip-triggers", "--no-autocommit",
	}, "orders"), data[0].Dump.Args)
	require.Zero(t, data[0].Chunk)
	require.EqualValues(t, 4000, data[0].Estimate)
	require.Equal(t, engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "orders"}}, data[0].Covers)

	// One step per table with triggers, however many it has.
	triggers := steps(plan, PhaseTriggers)
	require.Len(t, triggers, 1)
	require.Equal(t, engine.Coverage{Kind: engine.CoverTriggers, Table: engine.Object{Name: "orders"}}, triggers[0].Covers)
	requireStrips(t, triggers[0])
	require.Equal(t, dumpArgs([]string{"--no-create-info", "--no-data", "--triggers", "--add-drop-trigger"}, "orders"), triggers[0].Dump.Args)

	// Routines and events name no table, and need --add-drop-table for
	// their DROP statements. A table may be called events: these steps
	// cover a kind, not a table.
	routines := steps(plan, PhaseRoutines)
	require.Len(t, routines, 1)
	require.Equal(t, engine.Coverage{Kind: engine.CoverRoutines}, routines[0].Covers)
	require.Equal(t, dumpArgs([]string{"--routines", "--no-create-info", "--no-data", "--skip-triggers", "--add-drop-table"}), routines[0].Dump.Args)
	events := steps(plan, PhaseEvents)
	require.Len(t, events, 1)
	require.Equal(t, engine.Coverage{Kind: engine.CoverEvents}, events[0].Covers)
	require.Equal(t, dumpArgs([]string{"--events", "--no-create-info", "--no-data", "--skip-triggers", "--add-drop-table"}), events[0].Dump.Args)

	views := steps(plan, PhaseViews)
	require.Len(t, views, 1)
	require.Equal(t, engine.Coverage{Kind: engine.CoverViews}, views[0].Covers)
	require.Equal(t, dumpArgs([]string{"--no-data", "--skip-triggers", "--add-drop-table"}, "totals"), views[0].Dump.Args)
	require.Equal(t, dropStandIns([]engine.Object{{Name: "totals"}}), views[0].Cleanup)
	for _, s := range append(append(routines, events...), views...) {
		requireStrips(t, s)
	}
	require.Empty(t, plan.Notices)
}

func TestDump_PasswordStaysOutOfCommands(t *testing.T) {
	t.Parallel()
	plan := planFor(t, fullSpec(), nil)
	loader, err := planner{}.Loader(testDst)
	require.NoError(t, err)

	calls := []engine.ToolCall{loader.Call}
	for _, s := range plan.Steps {
		calls = append(calls, s.Dump)
	}
	for _, call := range calls {
		require.NotContains(t, strings.Join(call.Args, " "), "ss")
		require.Empty(t, call.Env)
	}
	require.Equal(t, map[string]string{"source.cnf": "[client]\nloose-ssl-verify-server-cert=OFF\npassword=\"p\\\"a\\\\ss\"\n"}, plan.Files)
	// No password: still an option file, so the user's own are not read.
	require.Equal(t, map[string]string{"destination.cnf": "[client]\nloose-ssl-verify-server-cert=OFF\n"}, loader.Files)
}

func TestDump_LoggedInAlready(t *testing.T) {
	t.Parallel()
	src := engine.ToolAccess{Socket: "/tmp/siphon-session-1/s.sock", Database: "shop",
		Login: engine.Login{User: "app", Preauthenticated: true}}
	plan, err := planner{}.Dump(fullSpec(), nil, src)
	require.NoError(t, err)
	require.Empty(t, plan.Files, "no option file, and no password")
	want := []string{"--no-defaults", "--skip-ssl", "--protocol=socket", "--socket=/tmp/siphon-session-1/s.sock", "--user=app", "--default-character-set=utf8mb4"}
	for _, s := range plan.Steps {
		require.Equal(t, want, s.Dump.Args[:len(want)])
	}

	dst := engine.ToolAccess{Socket: "/tmp/siphon-session-2/s.sock", Database: "copy",
		Login: engine.Login{Password: "never used", Preauthenticated: true}}
	loader, err := planner{}.Loader(dst)
	require.NoError(t, err)
	require.Empty(t, loader.Files)
	require.Equal(t, []string{
		"--no-defaults", "--skip-ssl", "--protocol=socket", "--socket=/tmp/siphon-session-2/s.sock", "--default-character-set=utf8mb4",
		"--binary-mode", "--local-infile=0", "--comments", "--max-allowed-packet=1G", "--", "copy",
	}, loader.Call.Args)
	require.NotContains(t, strings.Join(loader.Call.Args, " "), "never used")
}

func TestDump_DataOnly(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{Content: engine.ContentDataReplace, Tables: []engine.TableWork{{Table: ordersTable}}}

	plan := planFor(t, spec, nil)
	require.Equal(t, []engine.Phase{PhaseClear, PhaseData}, phases(plan))
	clear := steps(plan, PhaseClear)[0]
	require.Empty(t, clear.Dump.Tool)
	require.Equal(t, engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "orders"}}, clear.Covers)
	require.Equal(t, "SET FOREIGN_KEY_CHECKS=0;\nTRUNCATE TABLE `orders`;\n", clear.Prologue)

	spec.Content = engine.ContentDataAppend
	require.Equal(t, []engine.Phase{PhaseData}, phases(planFor(t, spec, nil)))

	// The source's triggers on the tables say the destination's fire.
	plan = planFor(t, spec, Facts{TriggerTables: []string{"orders"}})
	require.Len(t, plan.Notices, 1)
	require.Equal(t, engine.NoticeTriggersFire, plan.Notices[0].Code)
	require.Contains(t, plan.Notices[0].Text, "triggers on: orders")
}

func TestDump_StructureOnly(t *testing.T) {
	t.Parallel()
	spec := fullSpec()
	spec.Content = engine.ContentStructure
	plan := planFor(t, spec, Facts{TriggerTables: []string{"orders"}})
	require.Equal(t, []engine.Phase{PhaseSchema, PhaseTriggers, PhaseRoutines, PhaseEvents, PhaseViews}, phases(plan))
	require.Empty(t, plan.Notices)
}

func TestDump_LockAndKeepDefiner(t *testing.T) {
	t.Parallel()
	spec := fullSpec()
	spec.Read = engine.PerTable{Lock: true}
	spec.KeepDefiner = true
	plan := planFor(t, spec, nil)

	data := steps(plan, PhaseData)[0].Dump.Args
	require.Contains(t, data, "--lock-tables")
	require.NotContains(t, data, "--single-transaction")
	for _, s := range plan.Steps {
		if s.Rewrite == nil {
			continue
		}
		var out bytes.Buffer
		line := "CREATE DEFINER=`root`@`%` VIEW v\n"
		require.NoError(t, s.Rewrite(strings.NewReader(line), &out))
		require.Equal(t, line, out.String(), "%s keeps its definer", s.Phase)
	}
}

func TestDump_Chunks(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{Read: engine.PerTable{ChunkRows: 100}, Tables: []engine.TableWork{{Table: ordersTable}, {Table: itemsTable}}}

	// Without the key's range the table moves in one piece.
	require.Len(t, steps(planFor(t, spec, nil), PhaseData), 2)

	plan := planFor(t, spec, Facts{Ranges: map[string]enginekit.KeyRange{"orders": {Low: 1, High: 400}}})
	// The first chunk before the others, so the table is not empty when they
	// load side by side, with the other tables.
	require.Equal(t, []engine.Phase{PhaseSchema, PhaseFirst, PhaseData}, phases(plan))
	data := append(steps(plan, PhaseFirst), steps(plan, PhaseData)...)
	require.Len(t, data, 5)
	require.Equal(t, 1, data[0].Chunk)
	chunks := []engine.Step{data[0], data[1], data[2], data[3]}
	require.Equal(t, "order items", data[4].Covers.Table.Name)
	wheres := []string{}
	for i, s := range chunks {
		require.Equal(t, i+1, s.Chunk)
		require.True(t, s.Parallel)
		require.EqualValues(t, 1000, s.Estimate)
		// Chunks load into one table side by side: not each in one long
		// transaction, which the tool would otherwise wrap them in.
		require.Contains(t, s.Dump.Args, "--skip-no-autocommit")
		require.NotContains(t, s.Dump.Args, "--no-autocommit")
		for _, arg := range s.Dump.Args {
			if where, ok := strings.CutPrefix(arg, "--where="); ok {
				wheres = append(wheres, where)
			}
		}
	}
	require.Equal(t, []string{"`id` < 101", "`id` >= 101 AND `id` < 201", "`id` >= 201 AND `id` < 301", "`id` >= 301"}, wheres)
	require.Zero(t, data[4].Chunk)
	require.Contains(t, data[4].Dump.Args, "--no-autocommit")

	// A filtered table is chunked within its filter.
	spec.Tables[0].Filter = engine.RowFilter{Where: "status = 'open'"}
	plan = planFor(t, spec, Facts{Ranges: map[string]enginekit.KeyRange{"orders": {Low: 1, High: 400}}})
	require.Contains(t, steps(plan, PhaseFirst)[0].Dump.Args, "--where=(status = 'open') AND `id` < 101")

	// A table whose range could not be read moves whole, and says so.
	plan = planFor(t, spec, Facts{Unsplit: map[string]string{"orders": "out of range"}})
	require.Len(t, steps(plan, PhaseData), 2)
	require.Equal(t, []engine.Notice{{Code: engine.NoticeNotChunked, Subject: "orders",
		Text: "orders is not split into chunks and moves in one piece: out of range"}}, plan.Notices)
}

func TestDump_FunctionsMissing(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{Views: []engine.Object{{Name: "customer_spending"}, {Name: "order_totals"}}}
	facts := Facts{ViewFunctions: map[string][]string{"customer_spending": {"customer_spend"}}}
	plan := planFor(t, spec, facts)
	require.Equal(t, []engine.Phase{PhaseViews}, phases(plan))
	require.Len(t, plan.Notices, 1)
	require.Equal(t, NoticeFunctionsMissing, plan.Notices[0].Code)
	require.Contains(t, plan.Notices[0].Text, "call stored functions (customer_spend) that must already be at the destination: customer_spending")

	// With routines the functions come along.
	spec.Routines = []engine.Routine{{Object: engine.Object{Name: "customer_spend"}, Type: engine.Function}}
	require.Empty(t, planFor(t, spec, facts).Notices)
}

func TestDump_Snapshot(t *testing.T) {
	t.Parallel()
	spec := fullSpec()
	spec.Read = engine.Snapshot{}
	plan := planFor(t, spec, nil)

	require.Len(t, plan.Steps, 1)
	step := plan.Steps[0]
	require.Equal(t, PhaseSnapshot, step.Phase)
	require.Equal(t, engine.Coverage{Kind: engine.CoverAll}, step.Covers)
	requireStrips(t, step)
	require.Equal(t, dropStandIns(spec.Views), step.Cleanup)
	args := step.Dump.Args
	for _, want := range []string{"--single-transaction", "--add-drop-table", "--create-options", "--triggers", "--routines", "--events"} {
		require.Contains(t, args, want)
	}
	require.NotContains(t, args, "--no-data")
	require.Equal(t, []string{"--", "shop", "orders", "order items", "totals"}, args[len(args)-5:])

	spec.Tables[0].Filter.Limit = 10
	_, err := planner{}.Dump(spec, nil, testSrc)
	require.ErrorContains(t, err, "rows cannot be filtered in a snapshot")

	// Rows replaced: the tables are emptied first.
	replace := engine.Spec{Read: engine.Snapshot{}, Content: engine.ContentDataReplace, Tables: []engine.TableWork{{Table: ordersTable}}}
	step = planFor(t, replace, nil).Steps[0]
	require.Equal(t, "SET FOREIGN_KEY_CHECKS=0;\nTRUNCATE TABLE `orders`;\n", step.Prologue)
	require.Contains(t, step.Dump.Args, "--no-create-info")
	require.Contains(t, step.Dump.Args, "--skip-triggers")

	// Routines alone: naming no table must not dump every one.
	routines := engine.Spec{Read: engine.Snapshot{}, Routines: fullSpec().Routines}
	args = planFor(t, routines, nil).Steps[0].Dump.Args
	require.Contains(t, args, "--no-create-info")
	require.Contains(t, args, "--no-data")
	require.Equal(t, []string{"--", "shop"}, args[len(args)-2:])

	_, err = planner{}.Dump(engine.Spec{Read: engine.Snapshot{}, Views: fullSpec().Views}, nil, testSrc)
	require.ErrorContains(t, err, "needs at least one table")
}

// Triggers and no table: the dump names the triggers' tables, or it would
// write the triggers of every table, those left out too.
func TestDump_SnapshotOfSomeTriggers(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{
		Read: engine.Snapshot{},
		Triggers: []engine.Trigger{
			{Object: engine.Object{Name: "t1"}, Table: engine.Object{Name: "orders"}},
			{Object: engine.Object{Name: "t2"}, Table: engine.Object{Name: "order items"}},
			{Object: engine.Object{Name: "t3"}, Table: engine.Object{Name: "orders"}},
		},
		Routines: fullSpec().Routines,
	}
	plan := planFor(t, spec, nil)
	require.Len(t, plan.Steps, 1)
	step := plan.Steps[0]
	require.Equal(t, engine.Coverage{Kind: engine.CoverAll}, step.Covers)
	require.Equal(t, dumpArgs([]string{
		"--single-transaction", "--quick", "--extended-insert", "--complete-insert", "--hex-blob", "--no-autocommit",
		"--no-create-info", "--no-data", "--triggers", "--add-drop-trigger", "--routines",
	}, "orders", "order items"), step.Dump.Args)
	require.Empty(t, step.Prologue)
	require.Empty(t, step.Cleanup)
}

func TestDump_Refusals(t *testing.T) {
	t.Parallel()
	src := testSrc
	src.Database = ""
	_, err := planner{}.Dump(fullSpec(), nil, src)
	require.ErrorContains(t, err, "names no database")

	_, err = planner{}.Dump(fullSpec(), nil, engine.ToolAccess{Path: "/data/x.db", Database: "x"})
	require.ErrorContains(t, err, "not in a file")
	_, err = planner{}.Dump(fullSpec(), nil, engine.ToolAccess{Database: "x"})
	require.ErrorContains(t, err, "nowhere to connect")
	_, err = planner{}.Dump(fullSpec(), "facts of another engine", testSrc)
	require.ErrorContains(t, err, "facts of another engine")

	type otherRead struct{ engine.Snapshot }
	spec := fullSpec()
	spec.Read = otherRead{}
	_, err = planner{}.Dump(spec, nil, testSrc)
	require.ErrorContains(t, err, "unknown read")
}

func TestDump_DefaultPort(t *testing.T) {
	t.Parallel()
	src := testSrc
	src.Port = 0
	plan, err := planner{}.Dump(fullSpec(), nil, src)
	require.NoError(t, err)
	require.Contains(t, plan.Steps[0].Dump.Args, "--port=3306")
}

func TestDump_IsPure(t *testing.T) {
	t.Parallel()
	facts := Facts{Ranges: map[string]enginekit.KeyRange{"orders": {Low: 1, High: 400}}}
	spec := fullSpec()
	spec.Read = engine.PerTable{ChunkRows: 100}
	one, other := planFor(t, spec, facts), planFor(t, spec, facts)
	require.Equal(t, one.Files, other.Files)
	require.Equal(t, one.Notices, other.Notices)
	require.Len(t, other.Steps, len(one.Steps))
	for i := range one.Steps {
		require.Equal(t, one.Steps[i].Rewrite == nil, other.Steps[i].Rewrite == nil)
		// Functions do not compare.
		one.Steps[i].Rewrite, other.Steps[i].Rewrite = nil, nil
	}
	require.Equal(t, one.Steps, other.Steps)
}

func TestLoader(t *testing.T) {
	t.Parallel()
	dst := testDst
	dst.Login.Password = "s3cret"
	loader, err := planner{}.Loader(dst)
	require.NoError(t, err)
	require.Equal(t, engine.ToolCall{Tool: LoadTool, Aliases: []string{"mysql"}, Args: []string{
		"--defaults-file=" + engine.FileRef("destination.cnf"),
		"--protocol=socket", "--socket=/tmp/siphon-x/mysql.sock", "--user=root", "--default-character-set=utf8mb4",
		"--binary-mode", "--local-infile=0", "--comments", "--max-allowed-packet=1G", "--", "copy",
	}}, loader.Call)
	require.Equal(t, map[string]string{"destination.cnf": "[client]\nloose-ssl-verify-server-cert=OFF\npassword=\"s3cret\"\n"}, loader.Files)

	dst.Database = ""
	_, err = planner{}.Loader(dst)
	require.ErrorContains(t, err, "names no database")
}

// requireStrips requires a step to take definers out of its dump.
func requireStrips(t *testing.T, step engine.Step) {
	t.Helper()
	require.NotNil(t, step.Rewrite)
	var out bytes.Buffer
	require.NoError(t, step.Rewrite(strings.NewReader("CREATE DEFINER=`root`@`%` VIEW v\n"), &out))
	require.Equal(t, "CREATE VIEW v\n", out.String())
}

func TestWhereClause(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 1, 8, 30, 0, 0, time.FixedZone("x", -6*3600))
	until := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		table  engine.Table
		filter engine.RowFilter
		bounds string
		want   string
	}{
		{name: "nothing", table: ordersTable},
		{name: "where", table: ordersTable, filter: engine.RowFilter{Where: "status = 'open' OR total > 5"},
			want: "(status = 'open' OR total > 5)"},
		{name: "window in utc", table: ordersTable, filter: engine.RowFilter{TimeColumn: "created_at", Since: since, Until: until},
			want: "`created_at` >= '2026-12-01 14:30:00' AND `created_at` < '2026-12-08 00:00:00'"},
		{name: "epoch column", table: ordersTable, filter: engine.RowFilter{TimeColumn: "stamp", Since: since},
			want: "`stamp` >= 1796135400"},
		{name: "limit by primary key", table: ordersTable, filter: engine.RowFilter{Limit: 100},
			want: "1=1 ORDER BY `id` DESC LIMIT 100"},
		{name: "limit by time", table: ordersTable, filter: engine.RowFilter{TimeColumn: "created_at", Since: since, Limit: 5},
			want: "`created_at` >= '2026-12-01 14:30:00' ORDER BY `created_at` DESC LIMIT 5"},
		{name: "limit, composite key", table: itemsTable, filter: engine.RowFilter{Where: "x", Limit: 2},
			want: "(x) ORDER BY `order_id` DESC, `line` DESC LIMIT 2"},
		{name: "limit, no key", table: engine.Table{Object: engine.Object{Name: "log"}}, filter: engine.RowFilter{Limit: 2},
			want: "1=1 LIMIT 2"},
		{name: "chunk bounds", table: ordersTable, filter: engine.RowFilter{Where: "a"}, bounds: "`id` < 10",
			want: "(a) AND `id` < 10"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, whereClause(tt.table, tt.filter, tt.bounds))
		})
	}
}

func TestReduceError(t *testing.T) {
	t.Parallel()
	p := planner{}
	quoted := "--------------\nINSERT INTO `customers` VALUES (1,'secret@example.com')\n--------------\n\nERROR 1062 (23000) at line 15: Duplicate entry '1' for key 'PRIMARY'\n"
	require.Equal(t, "ERROR 1062 (23000) at line 15: Duplicate entry '1' for key 'PRIMARY'", p.ReduceError(quoted))
	require.Equal(t, "mariadb-dump: Got error: 1045: \"Access denied\"", p.ReduceError("mariadb-dump: Got error: 1045: \"Access denied\"\n"))
	require.Empty(t, p.ReduceError(""))
	long := strings.Repeat("x", 2000)
	require.Less(t, len(p.ReduceError(long)), 1000)

	// What a client that carries on says: each thing by its name, and nothing
	// of its code.
	many := "--------------\nCREATE PROCEDURE `we``ird x`()\nBEGIN\n  SELECT 'secret';\nERROR 5: not an error\nEND\n--------------\n\n" +
		"ERROR 1064 (42000) at line 8: You have an error near 'offset INT;\nEND' at line 3\n" +
		"--------------\n/*!50003 CREATE*/ /*!50003 TRIGGER `ai` AFTER INSERT ON `t` FOR EACH ROW SET @a = 'secret' */\n--------------\n\n" +
		"ERROR 1419 (HY000) at line 19: You do not have the SUPER privilege\n" +
		"--------------\nCREATE TRIGGER shop.ai BEFORE INSERT ON t FOR EACH ROW SET @a = 'secret'\n--------------\n\n" +
		"ERROR 1419 (HY000) at line 20: You do not have the SUPER privilege\n" +
		"--------------\n/*!50001 CREATE ALGORITHM=UNDEFINED */\n/*!50013 SQL SECURITY DEFINER */\n/*!50001 VIEW `big` AS select 'secret' */\n--------------\n\n" +
		"ERROR 1305 (42000) at line 30: FUNCTION f does not exist\n" +
		"--------------\nCREATE PROCEDURE \"ansi\"()\nSELECT 'secret'\n--------------\n\nERROR 1227 (42000) at line 40: Access denied\n"
	require.Equal(t, "procedure we`ird x: ERROR 1064 (42000) at line 8: You have an error near 'offset INT; END' at line 3; "+
		"trigger ai: ERROR 1419 (HY000) at line 19: You do not have the SUPER privilege; "+
		"trigger ai: ERROR 1419 (HY000) at line 20: You do not have the SUPER privilege; "+
		"view big: ERROR 1305 (42000) at line 30: FUNCTION f does not exist; "+
		"procedure ansi: ERROR 1227 (42000) at line 40: Access denied", p.ReduceError(many))
	require.True(t, refused(many))
	require.True(t, refused("ERROR: ASCII '\\0' appeared in the statement\n"))
	require.False(t, refused("mysql: Deprecated program name. It will be removed in a future release\n"))
	require.False(t, refused(""))
	// What is left of a statement too long to keep does not hide the error.
	require.Equal(t, "ERROR 1064 (42000) at line 8: near 'x'", p.ReduceError("  SELECT 'secret';\nEND\n--------------\n\nERROR 1064 (42000) at line 8: near 'x'\n"))
}

func TestLoader_Onward(t *testing.T) {
	t.Parallel()
	loader, err := planner{}.Loader(engine.ToolAccess{Host: "db", Database: "shop"})
	require.NoError(t, err)
	require.NotContains(t, loader.Call.Args, "--force")
	require.Contains(t, loader.Onward.Args, "--force")
	require.Contains(t, loader.Onward.Args, "--skip-reconnect")
	require.Equal(t, loader.Call.Args[len(loader.Call.Args)-2:], loader.Onward.Args[len(loader.Onward.Args)-2:])
}

func TestDump_ViewsAreLeftAlone(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{Routines: []engine.Routine{{Object: engine.Object{Name: "p"}}}, Events: []engine.Object{{Name: "e"}}}
	for _, step := range planFor(t, spec, Facts{Views: []string{"big", "old"}}).Steps {
		require.Contains(t, step.Dump.Args, "--ignore-table=shop.big", step.Phase)
		require.Contains(t, step.Dump.Args, "--ignore-table=shop.old", step.Phase)
	}
}

func TestCodeGrant(t *testing.T) {
	t.Parallel()
	for version, want := range map[string]string{
		"10.3.39-MariaDB-1:10.3.39+maria~ubu2004": "GRANT SELECT ON `mysql`.`proc` TO 'a@b'@'%'",
		"11.8.10-MariaDB-ubu2404-log":             "GRANT SHOW CREATE ROUTINE ON `shop`.* TO 'a@b'@'%'",
		"8.4.3":                                   "GRANT SHOW_ROUTINE ON *.* TO 'a@b'@'%'",
		"5.7.44-log":                              "GRANT SELECT ON `mysql`.`proc` TO 'a@b'@'%'",
	} {
		require.Equal(t, want, login{account: "a@b@%", database: "shop", version: version}.codeGrant(), version)
	}
}

func TestDropStandIns(t *testing.T) {
	t.Parallel()
	sql := dropStandIns([]engine.Object{{Name: "order_totals"}, {Name: "it's `odd`"}})
	require.Contains(t, sql, "TABLE_NAME = 'order_totals' AND VIEW_DEFINITION RLIKE '^select (1|NULL) AS")
	require.Contains(t, sql, "'DROP VIEW IF EXISTS `order_totals`'")
	// A name is quoted as a string, and as an identifier inside a string.
	require.Contains(t, sql, "TABLE_NAME = 'it''s `odd`'")
	require.Contains(t, sql, "'DROP VIEW IF EXISTS `it''s ``odd```'")
	require.Equal(t, 2, strings.Count(sql, "EXECUTE siphon_cleanup;"))
	require.Empty(t, dropStandIns(nil))
}

func TestStripDefiner(t *testing.T) {
	t.Parallel()
	in := strings.Join([]string{
		"CREATE DEFINER=`root`@`localhost` FUNCTION `f`() RETURNS int",
		"CREATE ALGORITHM=UNDEFINED DEFINER=`app``x`@`%` SQL SECURITY DEFINER VIEW `v` AS select 1",
		"/*!50017 DEFINER=`root`@`localhost`*/ /*!50003 TRIGGER t BEFORE INSERT ON x",
		"/*!50013 DEFINER=root@localhost SQL SECURITY DEFINER */",
		"CREATE DEFINER=\"go\"\"ne\"@\"10.0.0.%\" PROCEDURE \"ansi\"()",
		"CREATE TABLE `t` (`definer` int)",
		"  SET @x = 'CREATE DEFINER=`a`@`b` in a body';",
		"INSERT INTO `t` VALUES ('CREATE DEFINER=`root`@`%` PROCEDURE'),",
		"('DEFINER=`root`@`%` looks like a clause');",
		"last line without newline DEFINER=`a`@`b`",
	}, "\n")
	want := strings.Join([]string{
		"CREATE FUNCTION `f`() RETURNS int",
		"CREATE ALGORITHM=UNDEFINED SQL SECURITY DEFINER VIEW `v` AS select 1",
		"/*!50017*/ /*!50003 TRIGGER t BEFORE INSERT ON x",
		"/*!50013 SQL SECURITY DEFINER */",
		"CREATE PROCEDURE \"ansi\"()",
		"CREATE TABLE `t` (`definer` int)",
		"  SET @x = 'CREATE DEFINER=`a`@`b` in a body';",
		"INSERT INTO `t` VALUES ('CREATE DEFINER=`root`@`%` PROCEDURE'),",
		"('DEFINER=`root`@`%` looks like a clause');",
		"last line without newline DEFINER=`a`@`b`",
	}, "\n")

	var out bytes.Buffer
	require.NoError(t, eachLine(nil, stripDefiner)(strings.NewReader(in), &out))
	require.Equal(t, want, out.String())
}

func TestLocalSequences(t *testing.T) {
	t.Parallel()
	change := localSequences("it`s")
	require.Equal(t, "  `id` bigint(20) NOT NULL DEFAULT nextval(`seq`),\n",
		string(change([]byte("  `id` bigint(20) NOT NULL DEFAULT nextval(`it``s`.`seq`),\n"))))
	for _, line := range []string{
		"  `id` bigint(20) NOT NULL DEFAULT nextval(`other`.`seq`),\n",
		"INSERT INTO `a` VALUES ('nextval(`it``s`.`seq`)');\n",
	} {
		require.Equal(t, line, string(change([]byte(line))))
	}
	require.Nil(t, eachLine(nil, nil))
}

func TestLocalViews(t *testing.T) {
	t.Parallel()
	change := localViews("sh`op")
	require.Equal(t, "/*!50001 VIEW `big` AS select `orders`.`id` AS `id`,'it\\'s `sh``op`.' AS `it's`,`f`(1),`other`.`t`.`a` from `orders` */;\n",
		string(change([]byte("/*!50001 VIEW `big` AS select `sh``op`.`orders`.`id` AS `id`,'it\\'s `sh``op`.' AS `it's`,`sh``op`.`f`(1),`other`.`t`.`a` from `orders` */;\n"))))
	require.Equal(t, "CREATE ALGORITHM=UNDEFINED DEFINER=`a`@`%` SQL SECURITY DEFINER VIEW `v` AS select `t`.`id` AS `id` from `t`;\n",
		string(change([]byte("CREATE ALGORITHM=UNDEFINED DEFINER=`a`@`%` SQL SECURITY DEFINER VIEW `v` AS select `sh``op`.`t`.`id` AS `id` from `t`;\n"))))
	for _, line := range []string{"CREATE PROCEDURE `p`() SELECT `sh``op`.`t`.`id` FROM t ;;\n", "INSERT INTO `a` VALUES ('`sh``op`.`t`');\n", "/*!50001 VIEW `big` AS select 1 AS `a` */;\n"} {
		require.Equal(t, line, string(change([]byte(line))))
	}
}

func TestDump_Sequences(t *testing.T) {
	t.Parallel()
	sequence := engine.Table{Object: engine.Object{Name: "z"}}
	spec := engine.Spec{Tables: []engine.TableWork{{Table: ordersTable}, {Table: sequence}}}
	facts := Facts{Sequences: map[string]bool{"z": true}, Counters: map[string]uint64{"orders": 12}}
	names := func(spec engine.Spec) []string {
		var names []string
		for _, step := range planFor(t, spec, facts).Steps {
			names = append(names, engine.StepName(step.Phase, step.Covers, step.Chunk))
		}
		return names
	}
	require.Equal(t, []string{"schema z", "schema orders", "data orders", "sequences z"}, names(spec))
	spec.Content = engine.ContentDataReplace
	require.Equal(t, []string{"clear orders", "data orders", "sequences z"}, names(spec))
	require.Equal(t, "SET FOREIGN_KEY_CHECKS=0;\nALTER TABLE `orders` AUTO_INCREMENT=12;\nTRUNCATE TABLE `orders`;\nALTER TABLE `orders` AUTO_INCREMENT=12;\n",
		planFor(t, spec, facts).Steps[0].Prologue)
}

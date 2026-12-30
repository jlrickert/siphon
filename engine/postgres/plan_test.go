package postgres

import (
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
	"github.com/stretchr/testify/require"
)

var (
	source = engine.ToolAccess{
		Host: "db1", Port: 5433, Database: "shop",
		Login: engine.Login{User: "app", Password: `s3:cr\et`},
	}
	destination = engine.ToolAccess{
		Socket: "/tmp/siphon-x/.s.PGSQL.5432", Database: "copy",
		Login: engine.Login{User: "app", Password: "other"},
	}

	orders = engine.Table{
		Object: engine.Object{Name: "orders"}, Rows: 400, Bytes: 4096, PrimaryKey: []string{"id"},
		Columns: []engine.Column{{Name: "id", Type: "integer"}, {Name: "created_at", Type: "timestamp with time zone"}, {Name: "day", Type: "bigint"}},
	}
	auditLog = engine.Table{Object: engine.Object{Schema: "audit", Name: "Log Entries"}}
	items    = engine.Table{Object: engine.Object{Name: "order_items"}, Rows: 1200, Bytes: 9000, PrimaryKey: []string{"id"},
		Columns: []engine.Column{{Name: "id", Type: "bigint"}, {Name: "order_id", Type: "integer"}, {Name: "total", Type: "numeric"}}}
)

// srcConnection is how the source's tools connect.
var srcConnection = []string{"--host=db1", "--port=5433", "--username=app", "--dbname=shop", "--no-password"}

func dumpPlan(t *testing.T, spec engine.Spec, facts engine.Facts) *engine.DumpPlan {
	t.Helper()
	p, err := planner{}.Dump(spec, facts, source)
	require.NoError(t, err)
	return p
}

// requireRewrite requires a step's rewrite to do what want does.
func requireRewrite(t *testing.T, want, got engine.Rewrite) {
	t.Helper()
	require.NotNil(t, got)
	require.Equal(t, rewritten(t, want, dumped), rewritten(t, got, dumped))
}

func names(p *engine.DumpPlan) []string {
	var out []string
	for _, step := range p.Steps {
		name := string(step.Phase)
		if !step.Covers.Table.IsZero() {
			name += " " + step.Covers.Table.String()
		}
		if step.Chunk > 0 {
			name += "#" + string(rune('0'+step.Chunk))
		}
		out = append(out, name)
	}
	return out
}

func codes(notices []engine.Notice) []string {
	var out []string
	for _, n := range notices {
		out = append(out, n.Code)
	}
	return out
}

func TestEngine_Caps(t *testing.T) {
	t.Parallel()
	e := New()
	require.Equal(t, engine.PostgreSQL, e.Kind())
	caps := e.Caps()
	require.True(t, caps.Servers && caps.Network && caps.Snapshot && caps.ParallelData && caps.CreateDatabase && caps.Definers && caps.Others && caps.TriggersOfTables)
	require.False(t, caps.Lock, "pg_dump locks nothing more than it does anyway, so a lock is refused, not ignored")
	require.Equal(t, 5432, caps.DefaultPort)
	require.Equal(t, ".s.PGSQL.5433", e.ToolSocket(5433))
	require.Equal(t, ".s.PGSQL.5432", e.ToolSocket(0))
}

func TestDump_WholeDatabase(t *testing.T) {
	t.Parallel()
	p := dumpPlan(t, engine.Spec{
		Tables: []engine.TableWork{{Table: orders}, {Table: auditLog}},
		Others: true,
	}, Facts{Excluded: []engine.Object{{Name: "left out"}, {Schema: "x", Name: "v"}}})
	require.Equal(t, []string{"drop", "pre-data", "data orders", "data audit.Log Entries", "post-data"}, names(p))

	drop, pre, data, post := p.Steps[0], p.Steps[1], p.Steps[2], p.Steps[4]
	// Definitions are dumped together and run alone; rows run side by side.
	for _, step := range []engine.Step{drop, pre, post} {
		require.Equal(t, engine.Coverage{Kind: engine.CoverAll}, step.Covers)
		require.False(t, step.Parallel)
	}
	require.True(t, data.Parallel)
	require.Equal(t, engine.Coverage{Kind: engine.CoverTable, Table: orders.Object}, data.Covers)
	require.Equal(t, int64(4096), data.Estimate)

	connection := append(srcConnection, "--no-owner", "--no-privileges")
	exclude := []string{`--exclude-table="public"."left out"`, `--exclude-table="x"."v"`}
	require.Equal(t, append(append(connection, "--schema-only", "--clean", "--if-exists"), exclude...), drop.Dump.Args)
	require.Equal(t, append(append(connection, "--section=pre-data"), exclude...), pre.Dump.Args)
	// Rows are read with a query, which a rewrite has nothing to do for.
	require.Equal(t, LoadTool, data.Dump.Tool)
	require.Contains(t, data.Dump.Args, `--command=COPY (SELECT "id", "created_at", "day" FROM ONLY "public"."orders") TO STDOUT`)
	require.Contains(t, data.Dump.Args, "--command="+qualifiedNames)
	require.NotContains(t, data.Dump.Args, "--command="+extended)
	require.Nil(t, data.Rewrite)
	require.Equal(t, append(append(connection, "--section=post-data"), exclude...), post.Dump.Args)
	require.Equal(t, DumpTool, drop.Dump.Tool)

	requireRewrite(t, keepDrops, drop.Rewrite)
	requireRewrite(t, fixHeader, pre.Rewrite)
	requireRewrite(t, fixHeader, post.Rewrite)
	require.Empty(t, p.Notices)
}

func TestPlan_WhatIsInNoTable(t *testing.T) {
	t.Parallel()
	facts := Facts{Loose: []engine.Object{{Name: "tickets"}}, LargeObjects: true}
	spec := engine.Spec{Tables: []engine.TableWork{{Table: orders}}, Others: true}
	p := dumpPlan(t, spec, facts)
	require.Equal(t, []string{"drop", "pre-data", "data orders", "sequences", "post-data"}, names(p))
	args := p.Steps[3].Dump.Args
	require.Equal(t, `--command=SELECT format('SELECT pg_catalog.setval(%L, %s, %L);', '"public"."tickets"', last_value, is_called) FROM "public"."tickets"`, args[len(args)-1])
	require.Equal(t, engine.CoverAll, p.Steps[3].Covers.Kind)
	require.Equal(t, []string{NoticeLargeObjects}, codes(p.Notices))

	// pg_dump takes both in a snapshot of the whole database.
	spec.Read = engine.Snapshot{}
	p = dumpPlan(t, spec, facts)
	require.Equal(t, []string{"snapshot"}, names(p))
	require.Empty(t, p.Notices)
	spec.Others = false
	require.Equal(t, []string{NoticeLargeObjects}, codes(dumpPlan(t, spec, facts).Notices))
}

func TestPlan_RowsOnlyPgDumpWrites(t *testing.T) {
	t.Parallel()
	bare, computed := orders, items
	bare.Columns, computed.Columns = nil, []engine.Column{{Name: "one", Type: "integer"}}
	facts := Facts{Dumped: []string{auditLog.String()}, Generated: map[string][]string{"order_items": {"one"}}}
	p := dumpPlan(t, engine.Spec{Tables: []engine.TableWork{{Table: bare}, {Table: auditLog}, {Table: computed}}}, facts)
	for i, table := range []string{`"public"."orders"`, `"audit"."Log Entries"`, `"public"."order_items"`} {
		step := p.Steps[2+i]
		require.Equal(t, append(srcConnection, "--no-owner", "--no-privileges", "--data-only", "--table="+table), step.Dump.Args)
		requireRewrite(t, fixHeader, step.Rewrite)
	}
	// Some rows of one are the caller's choice, which pg_dump cannot make.
	p = dumpPlan(t, engine.Spec{Tables: []engine.TableWork{{Table: auditLog, Filter: engine.RowFilter{Limit: 1}}}}, facts)
	require.Equal(t, LoadTool, p.Steps[2].Dump.Tool)
}

func TestLoader(t *testing.T) {
	t.Parallel()
	loader, err := planner{}.Loader(destination)
	require.NoError(t, err)
	// The destination is a socket: its directory is the host.
	require.Equal(t, LoadTool, loader.Call.Tool)
	require.Equal(t, []string{"--host=/tmp/siphon-x", "--port=5432", "--username=app", "--dbname=copy", "--no-password",
		"--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--single-transaction"}, loader.Call.Args)
	require.Equal(t, map[string]string{"destination.pgpass": "*:*:*:*:other\n"}, loader.Files)
	require.Contains(t, loader.Call.Env, "PGPASSFILE="+engine.FileRef("destination.pgpass"))

	_, err = planner{}.Loader(engine.ToolAccess{Socket: "/tmp/x/not-a-socket", Database: "shop"})
	require.ErrorContains(t, err, "is not named")
	_, err = planner{}.Loader(engine.ToolAccess{Socket: "/tmp/x/.s.PGSQL.x", Database: "shop"})
	require.ErrorContains(t, err, "does not end in a port")
	_, err = planner{}.Loader(engine.ToolAccess{Host: "db"})
	require.ErrorContains(t, err, "no database")
	_, err = planner{}.Loader(engine.ToolAccess{Path: "/x.db", Database: "x"})
	require.ErrorContains(t, err, "is a file")
	_, err = planner{}.Loader(engine.ToolAccess{Database: "x"})
	require.ErrorContains(t, err, "nowhere to connect")

	// A host without a port is the default port.
	loader, err = planner{}.Loader(engine.ToolAccess{Host: "db", Database: "x"})
	require.NoError(t, err)
	require.Contains(t, loader.Call.Args, "--port=5432")
	require.NotContains(t, strings.Join(loader.Call.Args, " "), "--username")
}

func TestPlan_PasswordsAreOnlyInPrivateFiles(t *testing.T) {
	t.Parallel()
	p := dumpPlan(t, engine.Spec{Tables: []engine.TableWork{
		{Table: orders}, {Table: items, Filter: engine.RowFilter{Limit: 5}},
	}}, nil)
	loader, err := planner{}.Loader(destination)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"source.pgpass": `*:*:*:*:s3\:cr\\et` + "\n"}, p.Files)

	calls := []engine.ToolCall{loader.Call}
	for _, step := range p.Steps {
		if step.Dump.Tool != "" {
			calls = append(calls, step.Dump)
			require.Contains(t, step.Dump.Env, "PGPASSFILE="+engine.FileRef("source.pgpass"))
		}
	}
	require.Greater(t, len(calls), 3)
	for _, call := range calls {
		text := strings.Join(append(call.Args, call.Env...), " ")
		require.NotContains(t, text, "s3")
		require.NotContains(t, text, "other")
		// What the environment siphon runs in says cannot send the tools
		// elsewhere, or log them in with another password.
		require.Contains(t, call.Env, "PGPASSWORD=")
		require.Contains(t, call.Env, "PGHOSTADDR=")
		require.Contains(t, call.Args, "--no-password")
	}
}

func TestPlan_NoPasswordStillKeepsThePgpassOut(t *testing.T) {
	t.Parallel()
	access := source
	access.Login.Password = ""
	p, err := planner{}.Dump(engine.Spec{Tables: []engine.TableWork{{Table: orders}}}, nil, access)
	require.NoError(t, err)
	// An empty file, so the user's ~/.pgpass is not read for a password.
	require.Equal(t, map[string]string{"source.pgpass": ""}, p.Files)
}

func TestPlan_AnAgentSessionGetsNoPasswordFile(t *testing.T) {
	t.Parallel()
	access := engine.ToolAccess{
		Socket: "/tmp/agent-1/.s.PGSQL.5432", Database: "shop",
		Login: engine.Login{Preauthenticated: true},
	}
	p, err := planner{}.Dump(engine.Spec{Tables: []engine.TableWork{{Table: orders}}, Others: true}, nil, access)
	require.NoError(t, err)
	require.Empty(t, p.Files)
	loader, err := planner{}.Loader(access)
	require.NoError(t, err)
	require.Empty(t, loader.Files)
	for _, call := range []engine.ToolCall{p.Steps[0].Dump, loader.Call} {
		require.Equal(t, []string{"--host=/tmp/agent-1", "--port=5432", "--dbname=shop", "--no-password"}, call.Args[:4])
		for _, env := range call.Env {
			require.NotContains(t, env, "PGPASSFILE")
		}
	}
}

func TestPlan_ScopedSelectionNamesItsTables(t *testing.T) {
	t.Parallel()
	p := dumpPlan(t, engine.Spec{
		Tables:      []engine.TableWork{{Table: orders}},
		Views:       []engine.Object{{Name: "order_totals"}},
		KeepDefiner: true,
	}, Facts{Excluded: []engine.Object{{Name: "ignored without Others"}}})
	require.Equal(t, append(srcConnection, "--section=pre-data", `--table="public"."orders"`, `--table="public"."order_totals"`),
		p.Steps[1].Dump.Args)

	// Nothing selected that has a definition: nothing is dumped.
	p = dumpPlan(t, engine.Spec{}, nil)
	require.Empty(t, p.Steps)

	// Triggers alone cannot be dumped: pg_dump takes them with their tables.
	_, err := planner{}.Dump(engine.Spec{Content: engine.ContentStructure,
		Triggers: []engine.Trigger{{Object: engine.Object{Name: "trg"}, Table: engine.Object{Name: "orders"}}}}, nil, source)
	require.ErrorIs(t, err, engine.ErrUnsupported)
}

func TestPlan_OnlyRoutinesIsTheDatabaseLessEveryTable(t *testing.T) {
	t.Parallel()
	p := dumpPlan(t, engine.Spec{
		Content: engine.ContentStructure, Others: true,
		Routines: []engine.Routine{{Object: engine.Object{Name: "f"}, Type: engine.Function}},
	}, Facts{Excluded: []engine.Object{{Name: "orders"}, {Name: "order_totals"}}})
	require.Equal(t, []string{"drop", "pre-data", "post-data"}, names(p))
	require.Equal(t, append(srcConnection, "--no-owner", "--no-privileges", "--section=pre-data",
		`--exclude-table="public"."orders"`, `--exclude-table="public"."order_totals"`), p.Steps[1].Dump.Args)
}

func TestPlan_FilteredRowsAreReadWithAQuery(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 12, 1, 8, 30, 0, 0, time.FixedZone("CST", -6*3600))
	withGenerated := orders
	withGenerated.Columns = append(append([]engine.Column(nil), orders.Columns...), engine.Column{Name: "computed", Type: "integer"})
	p := dumpPlan(t, engine.Spec{
		Tables: []engine.TableWork{{Table: withGenerated, Filter: engine.RowFilter{
			Where: "status = 'paid'", TimeColumn: "created_at", Since: since, Limit: 10,
		}}},
		Others: true,
	}, Facts{
		Generated: map[string][]string{"orders": {"computed"}},
		Sequences: map[string][]engine.Object{"orders": {{Name: "orders_id_seq"}}},
	})
	require.Equal(t, []string{NoticeKeysNotValid}, codes(p.Notices))
	require.Contains(t, p.Notices[0].Text, "NOT VALID")

	data := p.Steps[2]
	require.Nil(t, data.Rewrite)
	dump := data.Dump
	require.Equal(t, LoadTool, dump.Tool)
	require.Contains(t, dump.Env, "PGOPTIONS=-c default_transaction_read_only=on")
	require.Equal(t, append(srcConnection, "--no-psqlrc", "--quiet", "--no-align", "--tuples-only", "--set=ON_ERROR_STOP=1"),
		dump.Args[:len(dump.Args)-7])
	commands := dump.Args[len(dump.Args)-7:]
	// The session is read-only before anything runs.
	require.Equal(t, `--command=SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY`, commands[0])
	require.Equal(t, "--command="+rowSettings, commands[1])
	require.Equal(t, "--command=SELECT "+quoteLiteral(loadSettings+
		`COPY "public"."orders" ("id", "created_at", "day") FROM stdin;`), commands[2])
	// The rows, which hold the raw Where, go in the extended protocol, under the
	// login's own search path.
	require.Equal(t, `--command=\bind`, commands[3])
	require.Equal(t, `--command=COPY (SELECT "id", "created_at", "day" FROM ONLY "public"."orders" `+
		`WHERE (status = 'paid') AND "created_at" >= '2026-12-01 14:30:00+00' ORDER BY "created_at" DESC LIMIT 10) TO STDOUT`, commands[4])
	require.Equal(t, `--command=SELECT chr(92) || '.'`, commands[5])
	require.Equal(t, `--command=SELECT format('SELECT pg_catalog.setval(%L, %s, %L);', '"public"."orders_id_seq"', last_value, is_called) FROM "public"."orders_id_seq"`,
		commands[6])

	// With rows left behind, foreign keys are added without checking them.
	post := p.Steps[3]
	requireRewrite(t, uncheckKeys, post.Rewrite)
}

func TestPlan_ChunksComeFromTheFacts(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{
		Tables: []engine.TableWork{{Table: orders}, {Table: items}},
		Read:   engine.PerTable{ChunkRows: 300},
	}
	facts := Facts{
		Ranges:    map[string]enginekit.KeyRange{"order_items": {Low: 1, High: 1200}},
		Sequences: map[string][]engine.Object{"order_items": {{Name: "order_items_id_seq"}}},
	}
	p := dumpPlan(t, spec, facts)
	// orders has no range among the facts, so it moves whole.
	require.Equal(t, []string{"drop", "pre-data", "data orders",
		"data order_items#1", "data order_items#2", "data order_items#3", "data order_items#4", "post-data"}, names(p))
	var bounds []string
	for _, step := range p.Steps[3:7] {
		require.True(t, step.Parallel)
		require.Equal(t, int64(9000/4), step.Estimate)
		bounds = append(bounds, step.Dump.Args[len(srcConnection)+5+4])
	}
	require.Contains(t, bounds[0], `WHERE "id" < 301)`)
	require.Contains(t, bounds[1], `WHERE "id" >= 301 AND "id" < 601)`)
	require.Contains(t, bounds[3], `WHERE "id" >= 901)`)
	// The sequences are set once, by the first chunk.
	require.Contains(t, strings.Join(p.Steps[3].Dump.Args, " "), "setval")
	require.NotContains(t, strings.Join(p.Steps[4].Dump.Args, " "), "setval")
	// Rows were not filtered: the keys are checked.
	requireRewrite(t, fixHeader, p.Steps[7].Rewrite)

	// A limit is the newest rows, not a range; without structure the
	// destination's keys decide the order, one table at a time.
	limited := spec
	limited.Tables = []engine.TableWork{{Table: items, Filter: engine.RowFilter{Limit: 10}}}
	require.Equal(t, []string{"drop", "pre-data", "data order_items", "post-data"}, names(dumpPlan(t, limited, facts)))
	dataOnly := spec
	dataOnly.Content = engine.ContentDataAppend
	// No foreign keys between them: by name.
	require.Equal(t, []string{"data order_items", "data orders"}, names(dumpPlan(t, dataOnly, facts)))
}

func TestPlan_DataOnly(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{
		Content: engine.ContentDataReplace,
		Tables:  []engine.TableWork{{Table: items}, {Table: auditLog}, {Table: orders}},
	}
	facts := Facts{
		References: map[string][]string{"order_items": {"orders"}},
		Triggers:   []engine.Trigger{{Object: engine.Object{Name: "trg"}, Table: engine.Object{Name: "order_items"}}},
	}
	p := dumpPlan(t, spec, facts)
	// Tables after the tables they refer to.
	require.Equal(t, []string{"clear", "data audit.Log Entries", "data orders", "data order_items"}, names(p))
	require.Equal(t, `TRUNCATE TABLE "public"."order_items", "audit"."Log Entries", "public"."orders";`+"\n", p.Steps[0].Prologue)
	require.Empty(t, p.Steps[0].Dump.Tool)
	require.Equal(t, engine.CoverAll, p.Steps[0].Covers.Kind)
	// The destination's foreign keys are in force: one table at a time.
	for _, step := range p.Steps {
		require.False(t, step.Parallel)
	}
	require.Equal(t, []string{engine.NoticeTriggersFire}, codes(p.Notices))
	require.Contains(t, p.Notices[0].Text, "order_items")
	// The destination's triggers find what they use by its search path.
	requireRewrite(t, keepSearchPath, p.Steps[1].Rewrite)

	spec.Content = engine.ContentDataAppend
	require.Equal(t, []string{"data audit.Log Entries", "data orders", "data order_items"}, names(dumpPlan(t, spec, facts)))

	// Keys in a circle: the order given, and a notice.
	facts.References["orders"] = []string{"order_items"}
	p = dumpPlan(t, spec, facts)
	require.Equal(t, []string{"data order_items", "data audit.Log Entries", "data orders"}, names(p))
	require.Contains(t, codes(p.Notices), NoticeForeignKeyLoop)
}

func TestPlan_TriggersMoveWithTheirTables(t *testing.T) {
	t.Parallel()
	trigger := engine.Trigger{Object: engine.Object{Name: "trg"}, Table: engine.Object{Name: "orders"}}
	spec := engine.Spec{Tables: []engine.TableWork{{Table: orders}}, Triggers: []engine.Trigger{trigger}}
	facts := Facts{Triggers: []engine.Trigger{trigger}}
	require.Empty(t, dumpPlan(t, spec, facts).Notices)

	spec.Triggers = nil
	p := dumpPlan(t, spec, facts)
	require.Equal(t, []string{NoticeTriggersKept}, codes(p.Notices))
	require.Equal(t, "orders", p.Notices[0].Subject)
}

func TestPlan_Snapshot(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{Tables: []engine.TableWork{{Table: orders}, {Table: items}}, Others: true, Read: engine.Snapshot{}}
	p := dumpPlan(t, spec, nil)
	require.Equal(t, []string{"snapshot"}, names(p))
	step := p.Steps[0]
	require.Equal(t, engine.CoverAll, step.Covers.Kind)
	requireRewrite(t, fixHeader, step.Rewrite)
	require.Equal(t, int64(4096+9000), step.Estimate)
	require.Equal(t, append(srcConnection, "--no-owner", "--no-privileges", "--clean", "--if-exists"), step.Dump.Args)

	spec.Content = engine.ContentStructure
	require.Contains(t, dumpPlan(t, spec, nil).Steps[0].Dump.Args, "--schema-only")
	spec.Content = engine.ContentDataReplace
	step = dumpPlan(t, spec, nil).Steps[0]
	require.Contains(t, step.Dump.Args, "--data-only")
	requireRewrite(t, keepSearchPath, step.Rewrite)
	require.Equal(t, `TRUNCATE TABLE "public"."orders", "public"."order_items";`+"\n", step.Prologue)

	spec.Tables[0].Filter = engine.RowFilter{Limit: 5}
	_, err := planner{}.Dump(spec, nil, source)
	require.ErrorContains(t, err, "cannot filter rows")

	_, err = planner{}.Dump(engine.Spec{Read: engine.Snapshot{}}, nil, source)
	require.ErrorContains(t, err, "nothing is selected")
}

func TestPlan_Refusals(t *testing.T) {
	t.Parallel()
	_, err := planner{}.Dump(engine.Spec{}, nil, engine.ToolAccess{Host: "db"})
	require.ErrorContains(t, err, "no database")
	_, err = planner{}.Dump(engine.Spec{Read: engine.PerTable{Lock: true}}, nil, source)
	require.ErrorIs(t, err, engine.ErrUnsupported)
	_, err = planner{}.Dump(engine.Spec{}, struct{}{}, source)
	require.ErrorContains(t, err, "another engine")
}

func TestPlan_IsPure(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{
		Tables: []engine.TableWork{{Table: orders, Filter: engine.RowFilter{Where: "id > 1"}}, {Table: items}, {Table: auditLog}},
		Read:   engine.PerTable{ChunkRows: 100}, Others: true,
	}
	facts := Facts{Ranges: map[string]enginekit.KeyRange{"order_items": {Low: 1, High: 1200}}, Excluded: []engine.Object{{Name: "a"}}}
	once, again := dumpPlan(t, spec, facts), dumpPlan(t, spec, facts)
	for i := range once.Steps {
		// Functions do not compare.
		once.Steps[i].Rewrite, again.Steps[i].Rewrite = nil, nil
	}
	require.Equal(t, once, again)
}

func TestSelectTail(t *testing.T) {
	t.Parallel()
	until := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	require.Empty(t, selectTail(orders, engine.RowFilter{}, ""))
	require.Equal(t, ` WHERE "id" >= 5 AND "id" < 9`, selectTail(orders, engine.RowFilter{}, `"id" >= 5 AND "id" < 9`))
	// An integer column holds seconds.
	require.Equal(t, ` WHERE "day" < 1796083200`, selectTail(orders, engine.RowFilter{TimeColumn: "day", Until: until}, ""))
	require.Equal(t, ` WHERE "created_at" < '2026-12-01 00:00:00.5+00'`,
		selectTail(orders, engine.RowFilter{TimeColumn: "created_at", Until: until.Add(500 * time.Millisecond)}, ""))
	require.Equal(t, ` ORDER BY "id" DESC LIMIT 3`, selectTail(orders, engine.RowFilter{Limit: 3}, ""))
	require.Equal(t, " LIMIT 3", selectTail(auditLog, engine.RowFilter{Limit: 3}, ""))
}

func TestReduceError(t *testing.T) {
	t.Parallel()
	reduce := planner{}.ReduceError
	require.Equal(t,
		`ERROR: duplicate key value violates unique constraint "customers_pkey" DETAIL: Key (id)=(1) already exists.`,
		reduce("psql:<stdin>:14: ERROR:  duplicate key value violates unique constraint \"customers_pkey\"\n"+
			"DETAIL:  Key (id)=(1) already exists.\nCONTEXT:  COPY customers, line 1: \"1\tada@example.com\"\n"))
	dependents := reduce("ERROR:  cannot drop table public.orders because other objects depend on it\n" +
		"DETAIL:  view public.order_totals depends on table public.orders\n" +
		"HINT:  Use DROP ... CASCADE to drop the dependent objects too.\n")
	require.Equal(t, "ERROR: cannot drop table public.orders because other objects depend on it "+
		"DETAIL: view public.order_totals depends on table public.orders "+
		"(a data-only move replaces a table's rows without dropping it)", dependents)
	require.Equal(t, `pg_dump: error: connection to server failed: FATAL: password authentication failed for user "app"`,
		reduce("pg_dump: error: connection to server failed: FATAL:  password authentication failed for user \"app\"\n"))
	require.Equal(t, "something else", reduce(" something else\n"))
	long := reduce("ERROR:  cannot drop type x because other objects depend on it\nDETAIL:  " + strings.Repeat("column c of table t depends on type x\n", 200))
	require.Less(t, len(long), 1300)
	require.True(t, strings.HasSuffix(long, "without dropping it)"))
}

func TestQuoting(t *testing.T) {
	t.Parallel()
	require.Equal(t, `"we""ird"`, quoteIdent(`we"ird`))
	require.Equal(t, `'it''s'`, quoteLiteral("it's"))
	require.Equal(t, `E'a\\b''c'`, quoteLiteral(`a\b'c`))
	require.Equal(t, `"public"."orders"`, qualified(engine.Object{Name: "orders"}))
	require.True(t, isInteger("bigint"))
	require.False(t, isInteger("numeric(10,2)"))
}

func TestCheckTool(t *testing.T) {
	t.Parallel()
	e := New()
	require.Equal(t, []int{17}, e.Series("17.6 (Debian 17.6-1.pgdg13+1)"))
	require.Nil(t, e.Series("unknown"))
	require.Empty(t, e.CheckTool("pg_dump (PostgreSQL) 18.1 (Debian 18.1-1)", "18.3"))
	require.Empty(t, e.CheckTool("pg_dump (PostgreSQL) 19.0", "18.3"))
	require.Empty(t, e.CheckTool("pg_dump", "18.3"))
	notices := e.CheckTool("pg_dump (PostgreSQL) 17.6", "18.3")
	require.Equal(t, []string{engine.NoticeToolOlder}, codes(notices))
	require.Contains(t, notices[0].Text, "of PostgreSQL 17 and the server of 18")
}

package postgres

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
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
	p, err := Planner{}.Dump(spec, facts, source)
	require.NoError(t, err)
	return p
}

func names(p *engine.DumpPlan) []string {
	var out []string
	for _, step := range p.Steps {
		name := string(step.Phase)
		if step.Covers.Table != "" {
			name += " " + step.Covers.Table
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
	require.True(t, caps.Servers && caps.Network && caps.Snapshot && caps.ParallelData && caps.CreateDatabase && caps.Definers && caps.Others)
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
	require.Equal(t, engine.Coverage{Kind: engine.CoverTable, Table: "orders"}, data.Covers)
	require.Equal(t, int64(4096), data.Estimate)

	connection := append(srcConnection, "--no-owner", "--no-privileges")
	exclude := []string{`--exclude-table="public"."left out"`, `--exclude-table="x"."v"`}
	require.Equal(t, append(append(connection, "--schema-only", "--clean", "--if-exists"), exclude...), drop.Dump.Args)
	require.Equal(t, append(append(connection, "--section=pre-data"), exclude...), pre.Dump.Args)
	require.Equal(t, append(connection, "--data-only", `--table="public"."orders"`), data.Dump.Args)
	require.Equal(t, append(connection, "--data-only", `--table="audit"."Log Entries"`), p.Steps[3].Dump.Args)
	require.Equal(t, append(append(connection, "--section=post-data"), exclude...), post.Dump.Args)
	require.Equal(t, DumpTool, drop.Dump.Tool)

	require.Equal(t, RewriteKeepDrops, drop.Rewrite)
	require.Equal(t, RewriteFixHeader, pre.Rewrite)
	require.Equal(t, RewriteFixHeader, data.Rewrite)
	require.Equal(t, RewriteFixHeader, post.Rewrite)
	require.Empty(t, p.Notices)
}

func TestLoader(t *testing.T) {
	t.Parallel()
	loader, err := Planner{}.Loader(destination)
	require.NoError(t, err)
	// The destination is a socket: its directory is the host.
	require.Equal(t, LoadTool, loader.Call.Tool)
	require.Equal(t, []string{"--host=/tmp/siphon-x", "--port=5432", "--username=app", "--dbname=copy", "--no-password",
		"--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--single-transaction"}, loader.Call.Args)
	require.Equal(t, map[string]string{"destination.pgpass": "*:*:*:*:other\n"}, loader.Files)
	require.Contains(t, loader.Call.Env, "PGPASSFILE="+engine.FileRef("destination.pgpass"))

	_, err = Planner{}.Loader(engine.ToolAccess{Socket: "/tmp/x/not-a-socket", Database: "shop"})
	require.ErrorContains(t, err, "is not named")
	_, err = Planner{}.Loader(engine.ToolAccess{Socket: "/tmp/x/.s.PGSQL.x", Database: "shop"})
	require.ErrorContains(t, err, "does not end in a port")
	_, err = Planner{}.Loader(engine.ToolAccess{Host: "db"})
	require.ErrorContains(t, err, "no database")
	_, err = Planner{}.Loader(engine.ToolAccess{Path: "/x.db", Database: "x"})
	require.ErrorContains(t, err, "is a file")
	_, err = Planner{}.Loader(engine.ToolAccess{Database: "x"})
	require.ErrorContains(t, err, "nowhere to connect")

	// A host without a port is the default port.
	loader, err = Planner{}.Loader(engine.ToolAccess{Host: "db", Database: "x"})
	require.NoError(t, err)
	require.Contains(t, loader.Call.Args, "--port=5432")
	require.NotContains(t, strings.Join(loader.Call.Args, " "), "--username")
}

func TestPlan_PasswordsAreOnlyInPrivateFiles(t *testing.T) {
	t.Parallel()
	p := dumpPlan(t, engine.Spec{Tables: []engine.TableWork{
		{Table: orders}, {Table: items, Filter: engine.RowFilter{Limit: 5}},
	}}, nil)
	loader, err := Planner{}.Loader(destination)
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
		require.NotContains(t, text, "cr")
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
	p, err := Planner{}.Dump(engine.Spec{Tables: []engine.TableWork{{Table: orders}}}, nil, access)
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
	p, err := Planner{}.Dump(engine.Spec{Tables: []engine.TableWork{{Table: orders}}, Others: true}, nil, access)
	require.NoError(t, err)
	require.Empty(t, p.Files)
	loader, err := Planner{}.Loader(access)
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
	_, err := Planner{}.Dump(engine.Spec{Content: engine.ContentStructure,
		Triggers: []engine.Trigger{{Object: engine.Object{Name: "trg"}, Table: "orders"}}}, nil, source)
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
	require.Empty(t, data.Rewrite)
	dump := data.Dump
	require.Equal(t, LoadTool, dump.Tool)
	require.Subset(t, dump.Env, []string{"PGDATESTYLE=ISO", "PGTZ=UTC", "PGCLIENTENCODING=UTF8",
		"PGOPTIONS=-c intervalstyle=postgres -c extra_float_digits=3 -c default_transaction_read_only=on"})
	require.Equal(t, append(srcConnection, "--no-psqlrc", "--quiet", "--no-align", "--tuples-only", "--set=ON_ERROR_STOP=1"),
		dump.Args[:len(dump.Args)-6])
	commands := dump.Args[len(dump.Args)-6:]
	// The session is read-only before anything runs.
	require.Equal(t, `--command=SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY`, commands[0])
	require.Equal(t, `--command=SELECT 'SET client_encoding = ''UTF8'';`+"\n"+`SET standard_conforming_strings = on;`+"\n"+
		`COPY "public"."orders" ("id", "created_at", "day") FROM stdin;'`, commands[1])
	// The rows, which hold the raw Where, go in the extended protocol.
	require.Equal(t, `--command=\bind`, commands[2])
	require.Equal(t, `--command=COPY (SELECT "id", "created_at", "day" FROM ONLY "public"."orders" `+
		`WHERE (status = 'paid') AND "created_at" >= '2026-12-01 14:30:00+00' ORDER BY "created_at" DESC LIMIT 10) TO STDOUT`, commands[3])
	require.Equal(t, `--command=SELECT chr(92) || '.'`, commands[4])
	require.Equal(t, `--command=SELECT format('SELECT pg_catalog.setval(%L, %s, %L);', '"public"."orders_id_seq"', last_value, is_called) FROM "public"."orders_id_seq"`,
		commands[5])

	// With rows left behind, foreign keys are added without checking them.
	post := p.Steps[3]
	require.Equal(t, RewriteUncheckKeys, post.Rewrite)
	rewrite, err := Planner{}.Rewrite(post.Rewrite)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, rewrite(strings.NewReader(
		"ALTER TABLE ONLY public.order_items\n    ADD CONSTRAINT fk FOREIGN KEY (order_id) REFERENCES public.orders(id);\n"), &out))
	require.Contains(t, out.String(), "REFERENCES public.orders(id) NOT VALID;")
}

func TestPlan_ChunksComeFromTheFacts(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{
		Tables: []engine.TableWork{{Table: orders}, {Table: items}},
		Read:   engine.PerTable{ChunkRows: 300},
	}
	facts := Facts{
		Ranges:    map[string]KeyRange{"order_items": {Low: 1, High: 1200}},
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
		require.Equal(t, `--command=\bind`, step.Dump.Args[len(srcConnection)+5+2])
		bounds = append(bounds, step.Dump.Args[len(srcConnection)+5+3])
	}
	require.Contains(t, bounds[0], `WHERE "id" < 301)`)
	require.Contains(t, bounds[1], `WHERE "id" >= 301 AND "id" < 601)`)
	require.Contains(t, bounds[3], `WHERE "id" >= 901)`)
	// The sequences are set once, by the first chunk.
	require.Contains(t, strings.Join(p.Steps[3].Dump.Args, " "), "setval")
	require.NotContains(t, strings.Join(p.Steps[4].Dump.Args, " "), "setval")
	// Rows were not filtered: the keys are checked.
	require.Equal(t, RewriteFixHeader, p.Steps[7].Rewrite)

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
		Triggers:   []engine.Trigger{{Object: engine.Object{Name: "trg"}, Table: "order_items"}},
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
	require.Equal(t, []string{NoticeTriggersFire}, codes(p.Notices))
	require.Contains(t, p.Notices[0].Text, "order_items")
	// The destination's triggers find what they use by its search path.
	require.Equal(t, RewriteRowsHeader, p.Steps[1].Rewrite)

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
	trigger := engine.Trigger{Object: engine.Object{Name: "trg"}, Table: "orders"}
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
	require.Equal(t, RewriteFixHeader, step.Rewrite)
	require.Equal(t, int64(4096+9000), step.Estimate)
	require.Equal(t, append(srcConnection, "--no-owner", "--no-privileges", "--clean", "--if-exists"), step.Dump.Args)

	spec.Content = engine.ContentStructure
	require.Contains(t, dumpPlan(t, spec, nil).Steps[0].Dump.Args, "--schema-only")
	spec.Content = engine.ContentDataReplace
	step = dumpPlan(t, spec, nil).Steps[0]
	require.Contains(t, step.Dump.Args, "--data-only")
	require.Equal(t, RewriteRowsHeader, step.Rewrite)
	require.Equal(t, `TRUNCATE TABLE "public"."orders", "public"."order_items";`+"\n", step.Prologue)

	spec.Tables[0].Filter = engine.RowFilter{Limit: 5}
	_, err := Planner{}.Dump(spec, nil, source)
	require.ErrorContains(t, err, "cannot filter rows")

	_, err = Planner{}.Dump(engine.Spec{Read: engine.Snapshot{}}, nil, source)
	require.ErrorContains(t, err, "nothing is selected")
}

func TestPlan_Refusals(t *testing.T) {
	t.Parallel()
	_, err := Planner{}.Dump(engine.Spec{}, nil, engine.ToolAccess{Host: "db"})
	require.ErrorContains(t, err, "no database")
	_, err = Planner{}.Dump(engine.Spec{Read: engine.PerTable{Lock: true}}, nil, source)
	require.ErrorIs(t, err, engine.ErrUnsupported)
	_, err = Planner{}.Dump(engine.Spec{}, struct{}{}, source)
	require.ErrorContains(t, err, "another engine")
	_, err = Planner{}.Rewrite("strip-definer")
	require.Error(t, err)
	for _, id := range []engine.RewriteID{RewriteFixHeader, RewriteKeepDrops, RewriteUncheckKeys, RewriteRowsHeader} {
		rewrite, err := Planner{}.Rewrite(id)
		require.NoError(t, err, id)
		require.NotNil(t, rewrite, id)
	}

	// Facts by pointer serve as well.
	p, err := Planner{}.Dump(engine.Spec{Tables: []engine.TableWork{{Table: orders}}, Others: true},
		&Facts{Excluded: []engine.Object{{Name: "x"}}}, source)
	require.NoError(t, err)
	require.Contains(t, p.Steps[0].Dump.Args, `--exclude-table="public"."x"`)
}

func TestPlan_IsPure(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{
		Tables: []engine.TableWork{{Table: orders, Filter: engine.RowFilter{Where: "id > 1"}}, {Table: items}, {Table: auditLog}},
		Read:   engine.PerTable{ChunkRows: 100}, Others: true,
	}
	facts := Facts{Ranges: map[string]KeyRange{"order_items": {Low: 1, High: 1200}}, Excluded: []engine.Object{{Name: "a"}}}
	require.Equal(t, dumpPlan(t, spec, facts), dumpPlan(t, spec, facts))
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
	reduce := Planner{}.ReduceError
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

package fakeengine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
	"github.com/jlrickert/siphon/internal/job"
	"github.com/jlrickert/siphon/internal/proc"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	RunToolIfAsked()
	os.Exit(m.Run())
}

func TestShop(t *testing.T) {
	t.Parallel()
	inv := Shop().Inventory()
	counts := map[string]int64{}
	for _, table := range inv.Tables {
		counts[table.Name] = table.Rows
	}
	require.Equal(t, map[string]int64{"customers": 50, "products": 30, "orders": 400, "order_items": 1200}, counts)
	require.Len(t, inv.Views, 1)
	require.Len(t, inv.Routines, 2)
	require.Equal(t, []engine.Trigger{{Object: engine.Object{Name: "trg_order_items_after_insert"}, Table: engine.Object{Name: "order_items"}}}, inv.Triggers)
}

func TestQuery(t *testing.T) {
	t.Parallel()
	db := Shop()
	run := func(statement string, opts engine.QueryOptions) *engine.QueryResult {
		t.Helper()
		result, _, err := db.run(statement, opts)
		require.NoError(t, err, statement)
		return result
	}
	require.Equal(t, [][]string{{"400"}}, run("SELECT COUNT(*) FROM orders", engine.QueryOptions{}).Rows)
	require.Equal(t, [][]string{{"400"}}, run("SELECT MAX(id) FROM orders;", engine.QueryOptions{}).Rows)
	require.Equal(t, [][]string{{"1"}}, run("SELECT MIN(id) FROM orders WHERE created_at >= '2025-01-01 00:00:00'", engine.QueryOptions{}).Rows)
	cheap := run(`SELECT COUNT(*) FROM products WHERE (price < 50) AND "created_at" >= '2025-12-01 00:00:00'`, engine.QueryOptions{})
	require.Equal(t, [][]string{{"6"}}, cheap.Rows)

	rows := run("SELECT id, name FROM customers WHERE id <= 3 OR id = 50 ORDER BY 1", engine.QueryOptions{MaxRows: 3})
	require.Equal(t, []string{"id", "name"}, rows.Columns)
	require.Equal(t, [][]string{{"1", "Customer 1"}, {"2", "Customer 2"}, {"3", "Customer 3"}}, rows.Rows)
	require.True(t, rows.Truncated)

	// Read-only is the server's refusal, whatever the statement looks like.
	for _, statement := range []string{"DELETE FROM orders", "CALL purge(orders)", "UPDATE orders SET status = 'x'"} {
		_, _, err := db.run(statement, engine.QueryOptions{ReadOnly: true})
		require.ErrorContains(t, err, "read-only", statement)
	}
	require.EqualValues(t, 390, run("DELETE FROM orders WHERE id > 10", engine.QueryOptions{Write: true}).Affected)
	require.Equal(t, [][]string{{"10"}}, run("SELECT COUNT(*) FROM orders", engine.QueryOptions{}).Rows)

	for _, bad := range []string{"SELECT 1; SELECT 2", "DROP TABLE orders", "SELECT * FROM nope", "SELECT nope FROM orders"} {
		_, _, err := db.run(bad, engine.QueryOptions{})
		require.Error(t, err, bad)
	}
}

func TestSelectWithFilter(t *testing.T) {
	t.Parallel()
	orders := Shop().Tables["orders"]
	table := engine.Table{Object: engine.Object{Name: "orders"}, PrimaryKey: []string{"id"}, Columns: orders.Def.Columns}
	since := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)

	conditions, tail := enginekit.Render(engine.RowFilter{Limit: 5}, table, "", filterSyntax)
	rows, err := orders.Select(conditions, tail)
	require.NoError(t, err)
	require.Len(t, rows, 5)
	require.Equal(t, "396", rows[0][0], "the newest by key, in key order")

	conditions, tail = enginekit.Render(engine.RowFilter{TimeColumn: "created_at", Since: since, Where: "status = 'paid'"}, table, `"id" >= 2 AND "id" < 30`, filterSyntax)
	rows, err = orders.Select(conditions, tail)
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	for _, row := range rows {
		require.Equal(t, "paid", row[2])
		require.GreaterOrEqual(t, row[4], "2025-12-01 00:00:00")
	}
}

func TestApplyIsAllOrNothing(t *testing.T) {
	t.Parallel()
	db := Shop()
	_, err := db.Apply([]Statement{
		{Op: OpTruncate, Name: "orders"},
		{Op: OpInsert, Name: "orders", Values: []string{"1", "1", "open", "0", "2026-01-01 00:00:00"}},
		{Op: OpInsert, Name: "orders", Values: []string{"1", "1", "open", "0", "2026-01-01 00:00:00"}},
	})
	require.ErrorContains(t, err, "duplicate key 1 in orders, in statement:")
	require.Len(t, db.Tables["orders"].Rows, 400)
	require.Equal(t, "ERROR: duplicate key 1 in orders", reduceError(err.Error()))
}

func TestStripDefiner(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	in := Statement{Op: OpCreateView, Name: "v", Definer: "root@localhost"}.Line() + Statement{Op: OpInsert, Name: "t", Values: []string{"definer"}}.Line()
	require.NoError(t, stripDefiner(strings.NewReader(in), &out))
	require.Equal(t, Statement{Op: OpCreateView, Name: "v"}.Line()+Statement{Op: OpInsert, Name: "t", Values: []string{"definer"}}.Line(), out.String())
}

// The tools are real processes, reached over the server's port, logging in
// with the password the plan's private file holds.
func TestToolsMoveADatabase(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	server, err := StartServer(ServerOptions{Password: "hunter2"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	server.Put("src", Shop())
	server.Put("dst", NewDB())

	e := New(Options{})
	target := engine.Target{Kind: Kind, Address: server.Address(), User: "app", Credential: engine.Password{Value: "hunter2"}}
	ctx := context.Background()
	link := func(db string) engine.Link {
		l, err := connect.Direct(rt).Connect(ctx, target, engine.Need{Database: db, Tools: true})
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	srcLink, dstLink := link("src"), link("dst")
	session, err := e.Open(ctx, srcLink, "src")
	require.NoError(t, err)
	defer func() { _ = session.Close() }()
	inv, err := session.Inventory(ctx, engine.InventoryOptions{})
	require.NoError(t, err)

	spec := engine.Spec{Read: engine.PerTable{ChunkRows: 100}, Views: inv.Views, Routines: inv.Routines, Triggers: inv.Triggers, Events: inv.Events}
	for _, table := range inv.Tables {
		spec.Tables = append(spec.Tables, engine.TableWork{Table: table})
	}
	facts, err := session.Facts(ctx, spec)
	require.NoError(t, err)
	planner := e.Planner()
	plan, err := planner.Dump(spec, facts, srcLink.Tools())
	require.NoError(t, err)
	loader, err := planner.Loader(dstLink.Tools())
	require.NoError(t, err)
	for _, step := range plan.Steps {
		require.NotContains(t, strings.Join(step.Dump.Args, " "), "hunter2")
	}
	chunks := 0
	for _, step := range plan.Steps {
		if step.Covers.Table.Name == "order_items" && step.Chunk > 0 {
			chunks++
		}
	}
	require.Equal(t, 12, chunks)

	files := map[string]string{}
	for k, v := range plan.Files {
		files[k] = v
	}
	for k, v := range loader.Files {
		files[k] = v
	}
	dump, err := proc.Find(DumpTool, nil, nil, LookPath)
	require.NoError(t, err)
	load, err := proc.Find(LoadTool, nil, nil, LookPath)
	require.NoError(t, err)
	result, err := job.Run(ctx, rt, job.Options{
		Steps: plan.Steps, Files: files, Jobs: 4,
		Source:      job.Dumps{Paths: map[string]string{DumpTool: dump}},
		Sink:        job.Load{Call: loader.Call, Path: load},
		ReduceError: planner.ReduceError,
	})
	require.NoError(t, err)
	require.NoError(t, result.Err())

	got, ok := server.Get("dst")
	require.True(t, ok)
	want := Shop()
	for name, table := range want.Tables {
		// Chunks load in any order; the rows are the same.
		rows, err := got.Tables[name].Select(nil, "")
		require.NoError(t, err)
		require.Equal(t, table.Rows, rows, name)
	}
	require.Empty(t, got.Views["order_totals"].Definer, "definers are stripped")
	require.Len(t, got.Triggers, 1)
	for _, login := range server.Logins() {
		require.Equal(t, "hunter2", login.Password)
	}
}

func TestFileFlavour(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	e := New(Options{Files: true})
	require.False(t, e.Caps().Servers)
	require.False(t, e.Caps().ParallelData)

	path, err := rt.HostPath("/data/app.fake")
	require.NoError(t, err)
	require.NoError(t, WriteFile(path, Shop()))
	l, err := connect.Direct(rt).Connect(context.Background(), engine.Target{Kind: FileKind, Address: engine.Address{Path: "/data/app.fake"}}, engine.Need{})
	require.NoError(t, err)
	session, err := e.Open(context.Background(), l, "")
	require.NoError(t, err)
	result, err := session.Query(context.Background(), "DELETE FROM orders WHERE id > 1", engine.QueryOptions{Write: true})
	require.NoError(t, err)
	require.EqualValues(t, 399, result.Affected)
	db, err := ReadFile(path)
	require.NoError(t, err)
	require.Len(t, db.Tables["orders"].Rows, 1)
	_, err = session.Databases(context.Background())
	require.ErrorIs(t, err, engine.ErrUnsupported)

	// A missing file is made when it is opened.
	missing := filepath.Join(filepath.Dir(path), "new.fake")
	l, err = connect.Direct(rt).Connect(context.Background(), engine.Target{Kind: FileKind, Address: engine.Address{Path: "/data/new.fake"}}, engine.Need{})
	require.NoError(t, err)
	_, err = e.Open(context.Background(), l, "")
	require.NoError(t, err)
	_, err = os.Stat(missing)
	require.NoError(t, err)
}

func TestServerRefusesAWrongPassword(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	server, err := StartServer(ServerOptions{Password: "hunter2"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	server.Put("shop", Shop())
	target := engine.Target{Kind: Kind, Address: server.Address(), User: "app", Credential: engine.Password{Value: "wrong"}}
	l, err := connect.Direct(sb.Runtime()).Connect(context.Background(), target, engine.Need{})
	require.NoError(t, err)
	_, err = New(Options{}).Open(context.Background(), l, "shop")
	require.ErrorContains(t, err, "access denied")
}

func TestOpen_AMissingDatabase(t *testing.T) {
	t.Parallel()
	server, err := StartServer(ServerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	l, err := connect.Direct(sandbox.NewSandbox(t, nil).Runtime()).Connect(context.Background(),
		engine.Target{Kind: Kind, Address: server.Address()}, engine.Need{})
	require.NoError(t, err)
	_, err = New(Options{}).Open(context.Background(), l, "nope")
	require.ErrorIs(t, err, engine.ErrNoSuchDatabase)
	require.EqualError(t, err, "nope: database does not exist")
}

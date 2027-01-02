//go:build integration

package sqlite_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/sqlite"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/stretchr/testify/require"
)

// These run in the stack's tools container, which has the sqlite3 shell:
// stack/stack.sh run go test -race -tags integration -count=1 ./engine/sqlite/...
// Every database is a file of the test's own, so nothing is shared.

// harness is a client on a sandbox's runtime, and files in it.
type harness struct {
	t      *testing.T
	rt     *toolkit.Runtime
	client *siphon.Client
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	if _, err := exec.LookPath(sqlite.Tool); err != nil {
		t.Fatalf("the sqlite3 shell is not installed: run this in the stack's tools container")
	}
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	require.NoError(t, rt.Mkdir("/data", 0o755, true))
	client, err := siphon.New(siphon.Options{Runtime: rt, Engines: []engine.Engine{sqlite.New()}, Connector: connect.Direct(rt), LookPath: exec.LookPath, Identities: conformance.Identities})
	require.NoError(t, err)
	return &harness{t: t, rt: rt, client: client}
}

// seeded returns a target for a new file, /data/NAME.db under a name of
// the test's own, holding the fixtures named (fixtures/sqlite/NAME.sql).
// They go in through the sqlite3 shell.
func (h *harness) seeded(t *testing.T, name string, fixtures ...string) engine.Target {
	t.Helper()
	target := h.empty(t, name)
	host, err := h.rt.HostPath(target.Address.Path)
	require.NoError(t, err)
	for _, fixture := range fixtures {
		script, err := os.Open(filepath.Join("..", "..", "fixtures", "sqlite", fixture+".sql"))
		require.NoError(t, err)
		load := exec.Command(sqlite.Tool, "-batch", "-bail", host)
		load.Stdin = script
		out, err := load.CombinedOutput()
		_ = script.Close()
		require.NoError(t, err, "%s: %s", fixture, out)
	}
	return target
}

// empty returns a target for a new, empty database file.
func (h *harness) empty(t *testing.T, name string) engine.Target {
	t.Helper()
	target := h.missing(t, name)
	_, err := h.open(t, target.Address.Path).Exec("SELECT count(*) FROM sqlite_master")
	require.NoError(t, err)
	return target
}

// missing returns a target naming a file that does not exist.
func (h *harness) missing(t *testing.T, name string) engine.Target {
	t.Helper()
	path := "/data/" + conformance.Name(t, name) + ".db"
	return engine.Target{Name: name, Kind: engine.SQLite, Address: engine.Address{Path: path}}
}

// open opens the file of a runtime path with the driver, apart from
// siphon.
func (h *harness) open(t *testing.T, path string) *sql.DB {
	t.Helper()
	host, err := h.rt.HostPath(path)
	require.NoError(t, err)
	db, err := sql.Open("sqlite", host)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func (h *harness) transfer(t *testing.T, req siphon.TransferRequest) *siphon.TransferResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	job, err := h.client.PrepareTransfer(ctx, req)
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	result, err := job.Run(ctx, nil)
	require.NoError(t, err)
	for _, step := range result.Steps {
		require.Equal(t, engine.StatusDone, step.Status, "%s: %v", engine.StepName(step.Phase, step.Covers, step.Chunk), step.Err)
	}
	return result
}

func (h *harness) query(t *testing.T, on engine.Target, statement string) [][]string {
	t.Helper()
	result, err := h.client.Query(context.Background(), siphon.QueryRequest{On: on, SQL: statement})
	require.NoError(t, err, statement)
	return result.Rows
}

func (h *harness) inventory(t *testing.T, on engine.Target) *engine.Inventory {
	t.Helper()
	inspection, err := h.client.Inspect(context.Background(), on)
	require.NoError(t, err)
	return inspection.Inventory
}

func TestConformance_SQLite(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	conformance.Run(t, conformance.Harness{
		Client: h.client, Engine: sqlite.New(), DumpNeedle: "CREATE TABLE orders",
		Seeded:  func(t *testing.T) engine.Target { return h.seeded(t, "src", "shop") },
		Empty:   func(t *testing.T) engine.Target { return h.empty(t, "dst") },
		Missing: func(t *testing.T) engine.Target { return h.missing(t, "new") },
	})
}

// definitions are the CREATE statements of a file, by name.
func definitions(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query("SELECT name, sql FROM sqlite_master WHERE sql IS NOT NULL")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var name, definition string
		require.NoError(t, rows.Scan(&name, &definition))
		out[name] = definition
	}
	require.NoError(t, rows.Err())
	return out
}

func TestTransfer_ViewsAndTriggers(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	src, dst := h.seeded(t, "src", "shop", "objects"), h.empty(t, "dst")

	result := h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})
	var phases []string
	for _, step := range result.Steps {
		phases = append(phases, strings.TrimSpace(string(step.Phase)+" "+step.Covers.Table.String()))
	}
	require.Equal(t, []string{"views", "triggers order_items", "triggers paid_totals"}, phases[len(phases)-3:])
	// Again, over what is there.
	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})

	srcDB, dstDB := h.open(t, src.Address.Path), h.open(t, dst.Address.Path)
	require.Equal(t, definitions(t, srcDB), definitions(t, dstDB), "every definition as written, comments too")
	require.Equal(t, h.query(t, src, "SELECT * FROM paid_totals ORDER BY 1"), h.query(t, dst, "SELECT * FROM paid_totals ORDER BY 1"))
	require.Equal(t, h.query(t, src, "SELECT * FROM orders ORDER BY 1"), h.query(t, dst, "SELECT * FROM orders ORDER BY 1"),
		"the trigger on order_items did not fire while its rows were loaded")

	// Both triggers work where they arrived.
	h.query(t, dst, "INSERT INTO order_items (order_id, product_id, quantity, unit_price) VALUES (1, 1, 1, 100)")
	require.NotEqual(t, h.query(t, src, "SELECT total FROM orders WHERE id = 1"), h.query(t, dst, "SELECT total FROM orders WHERE id = 1"))
	paid := h.query(t, dst, "SELECT order_id FROM paid_totals ORDER BY 1 LIMIT 1")[0][0]
	h.query(t, dst, "DELETE FROM paid_totals WHERE order_id = "+paid)
	require.Equal(t, [][]string{{"cancelled"}}, h.query(t, dst, "SELECT status FROM orders WHERE id = "+paid))

	// Views and triggers alone, into a database that has the tables.
	only := h.empty(t, "only")
	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: only}, Content: engine.ContentStructure})
	h.query(t, only, "DROP VIEW paid_totals")
	h.query(t, only, "DROP VIEW order_totals")
	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: only},
		Selection: siphon.Only{Kinds: []siphon.ObjectKind{siphon.KindViews, siphon.KindTriggers}}})
	inv := h.inventory(t, only)
	require.Len(t, inv.Views, 2)
	require.Len(t, inv.Triggers, 2)

	// A snapshot carries them too.
	snap := h.empty(t, "snap")
	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: snap}, Read: engine.Snapshot{}})
	require.Equal(t, definitions(t, srcDB), definitions(t, h.open(t, snap.Address.Path)))
}

// columns of the edge table, each as what is stored: its type, and text
// and blobs as hex.
const edgeColumns = `SELECT id, typeof("select"), hex("select"), hex("double""quote"), typeof(blob_col), hex(blob_col),
	hex(emoji), hex(json_col), typeof(real_col), real_col FROM "odd name-with spaces" ORDER BY id`

func TestTransfer_AwkwardData(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	src := h.seeded(t, "src", "edge")
	dst := h.empty(t, "dst")
	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})

	require.Equal(t, h.query(t, src, edgeColumns), h.query(t, dst, edgeColumns), "byte for byte")
	inv := h.inventory(t, dst)
	require.Len(t, inv.Tables, 2)
	require.Equal(t, [][]string{{"0"}}, h.query(t, dst, "SELECT count(*) FROM empty_table"))

	// Through a file and back in by the shell, as a person would load it.
	file := filepath.Join(t.TempDir(), "edge.sql")
	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToFile{Path: file}})
	host, err := h.rt.HostPath(file)
	require.NoError(t, err)
	loaded := h.empty(t, "loaded")
	loadedHost, err := h.rt.HostPath(loaded.Address.Path)
	require.NoError(t, err)
	in, err := os.Open(host)
	require.NoError(t, err)
	defer func() { _ = in.Close() }()
	load := exec.Command(sqlite.Tool, "-batch", "-bail", loadedHost)
	load.Stdin = in
	out, err := load.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Equal(t, h.query(t, src, edgeColumns), h.query(t, loaded, edgeColumns))
}

func TestTransfer_KnownLosses(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	src, dst := h.empty(t, "src"), h.empty(t, "dst")
	db := h.open(t, src.Address.Path)
	_, err := db.Exec("CREATE TABLE crlf (\r\n  id INTEGER PRIMARY KEY,\r\n  note TEXT\r\n)")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO crlf VALUES (1, 'before' || char(0) || 'after'), (2, 'a' || char(13) || char(10) || 'b')")
	require.NoError(t, err)

	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})
	// Text is cut at a NUL, as the shell's own .dump cuts it.
	require.Equal(t, [][]string{{"1", "before"}, {"2", "a\r\nb"}}, h.query(t, dst, "SELECT * FROM crlf ORDER BY id"))
	// A definition loses its carriage returns, and nothing else.
	require.Equal(t, "CREATE TABLE crlf (\n  id INTEGER PRIMARY KEY,\n  note TEXT\n)", definitions(t, h.open(t, dst.Address.Path))["crlf"])
}

func TestTransfer_Autoincrement(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	src, dst := h.seeded(t, "src", "shop"), h.empty(t, "dst")
	// The counter is ahead of the largest key.
	h.query(t, src, "DELETE FROM customers WHERE id > 45")
	seq := "SELECT seq FROM sqlite_sequence WHERE name = 'customers'"

	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})
	require.Equal(t, [][]string{{"50"}}, h.query(t, dst, seq))
	require.Equal(t, [][]string{{"45"}}, h.query(t, dst, "SELECT max(id) FROM customers"))

	// Rows only: a counter ahead in the destination stays ahead.
	h.query(t, dst, "UPDATE sqlite_sequence SET seq = 70 WHERE name = 'customers'")
	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentDataReplace,
		Selection: siphon.Objects{Tables: []string{"customers"}}})
	require.Equal(t, [][]string{{"70"}}, h.query(t, dst, seq))
	h.query(t, dst, "INSERT INTO customers (email, name, created_at) VALUES ('new@example.com', 'New', '2026-01-01 00:00:00')")
	require.Equal(t, [][]string{{"71"}}, h.query(t, dst, "SELECT max(id) FROM customers"))
}

// Rows moved in, and those they replace, are not work for the destination's
// triggers.
func TestTransfer_RowsFireNoTriggers(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	src, dst := h.empty(t, "src"), h.empty(t, "dst")
	for _, target := range []engine.Target{src, dst} {
		h.query(t, target, "CREATE TABLE p (id integer PRIMARY KEY)")
		h.query(t, target, "CREATE TABLE log (what text)")
		h.query(t, target, "CREATE TRIGGER gone AFTER DELETE ON p BEGIN INSERT INTO log VALUES ('gone'); END")
		h.query(t, target, "CREATE TRIGGER came AFTER INSERT ON p BEGIN INSERT INTO log VALUES ('came'); END")
		h.query(t, target, "INSERT INTO p VALUES (1), (2)")
	}
	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentDataReplace,
		Selection: siphon.Objects{Tables: []string{"p"}}})
	require.Equal(t, [][]string{{"2"}}, h.query(t, dst, "SELECT count(*) FROM log"))
}

func TestTransfer_Large(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	src := h.seeded(t, "src", "large")
	digest := "SELECT count(*), sum(length(payload)), max(created_at), min(id), max(id) FROM events"
	want := h.query(t, src, digest)
	require.Equal(t, "300000", want[0][0])

	for i, read := range []engine.Read{engine.PerTable{}, engine.Snapshot{}} {
		dst := h.empty(t, fmt.Sprint("dst", i))
		h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Read: read})
		require.Equal(t, want, h.query(t, dst, digest))
		require.Equal(t, h.query(t, src, "SELECT * FROM events WHERE id % 9973 = 0 ORDER BY id"),
			h.query(t, dst, "SELECT * FROM events WHERE id % 9973 = 0 ORDER BY id"))
	}
}

// TestTransfer_IgnoresSqliterc writes a ~/.sqliterc, which the shell
// finds through the password database, not $HOME. So it runs only in the
// tools container, whose home is its own and thrown away with it, and not
// beside the parallel tests.
func TestTransfer_IgnoresSqliterc(t *testing.T) {
	if os.Getenv("SIPHON_STACK_STATE") == "" {
		t.Skip("writes ~/.sqliterc: only in the stack's tools container")
	}
	me, err := user.Current()
	require.NoError(t, err)
	rcPath := filepath.Join(me.HomeDir, ".sqliterc")
	if _, err := os.Stat(rcPath); err == nil {
		t.Skipf("%s is there already", rcPath)
	}

	h := newHarness(t)
	src, dst := h.seeded(t, "src", "shop"), h.seeded(t, "dst", "shop")
	h.query(t, dst, "DELETE FROM order_items WHERE id > 10")

	// What a person's ~/.sqliterc may well say, each of which would spoil a
	// dump or a load if it were read.
	rc := ".echo on\n.timer on\n.headers on\n.mode csv\n.nullvalue NIL\nPRAGMA foreign_keys = ON;\n"
	require.NoError(t, os.WriteFile(rcPath, []byte(rc), 0o600))
	t.Cleanup(func() { _ = os.Remove(rcPath) })

	// The shell reads it, when not told otherwise.
	probe := exec.Command(sqlite.Tool, "-batch", ":memory:")
	probe.Stdin = strings.NewReader("SELECT NULL AS n;\n")
	out, err := probe.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "NIL", "the rc file's .nullvalue")
	require.Contains(t, string(out), "Run Time", "the rc file's .timer")

	// Rows of orders and customers replaced, with order_items left out:
	// with foreign keys on, clearing orders would cascade into it.
	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentDataReplace,
		Selection: siphon.Objects{Tables: []string{"orders", "customers"}}})
	require.Equal(t, [][]string{{"10"}}, h.query(t, dst, "SELECT count(*) FROM order_items"))
	require.Equal(t, h.query(t, src, "SELECT * FROM orders ORDER BY id"), h.query(t, dst, "SELECT * FROM orders ORDER BY id"))

	// And into a file, which holds SQL and nothing the rc file would add.
	file := filepath.Join(t.TempDir(), "shop.sql")
	h.transfer(t, siphon.TransferRequest{From: src, To: siphon.ToFile{Path: file}, Selection: siphon.Objects{Tables: []string{"customers"}}})
	dump, err := h.rt.ReadFile(file)
	require.NoError(t, err)
	require.NotContains(t, string(dump), "Run Time")
	require.NotContains(t, string(dump), "NIL")
	require.Contains(t, string(dump), "INSERT INTO customers(")
}

func TestQuery_ReadOnlyTarget(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	src := h.seeded(t, "src", "shop")
	src.Policy.ReadOnly = true
	ctx := context.Background()

	result, err := h.client.Query(ctx, siphon.QueryRequest{On: src, SQL: "SELECT count(*) FROM orders"})
	require.NoError(t, err)
	require.True(t, result.ReadOnly)
	require.Equal(t, [][]string{{"400"}}, result.Rows)
	// Dressed as a read, it still cannot write: the file refuses it.
	_, err = h.client.Query(ctx, siphon.QueryRequest{On: src, SQL: "WITH x AS (SELECT 1) DELETE FROM orders"})
	require.Error(t, err)
	result, err = h.client.Query(ctx, siphon.QueryRequest{On: src, SQL: "SELECT count(*) FROM orders"})
	require.NoError(t, err)
	require.Equal(t, [][]string{{"400"}}, result.Rows)
}

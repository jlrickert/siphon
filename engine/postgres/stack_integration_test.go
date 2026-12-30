//go:build integration

package postgres_test

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/postgres"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/jlrickert/siphon/login"
	"github.com/jlrickert/siphon/transport"
	"github.com/stretchr/testify/require"
)

// shopAndMore are the shop's tables and the edge fixture's.
var shopAndMore = []string{"customers", "products", "orders", "order_items", `"Odd Name-with spaces"`, "empty_table"}

func TestSession_Inventory(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop", "objects", "edge")
	client := newClient(t)
	ctx := testContext(t, time.Minute)

	inspection, err := client.Inspect(ctx, src)
	require.NoError(t, err)
	require.NotEmpty(t, inspection.Version)
	inv := inspection.Inventory
	tables := map[string]engine.Table{}
	for _, table := range inv.Tables {
		tables[table.String()] = table
	}
	require.Len(t, tables, 6)
	require.Equal(t, []string{"id"}, tables["orders"].PrimaryKey)
	require.EqualValues(t, 400, tables["orders"].Rows)
	require.Positive(t, tables["orders"].Bytes)
	column, ok := tables["orders"].Column("status")
	require.True(t, ok)
	require.Equal(t, "order_status", column.Type)
	require.Contains(t, tables, "Odd Name-with spaces")
	require.Equal(t, []engine.Object{{Name: "order_totals"}}, inv.Views)
	require.ElementsMatch(t, []engine.Routine{
		{Object: engine.Object{Name: "cancel_order"}, Type: engine.Procedure},
		{Object: engine.Object{Name: "customer_spend"}, Type: engine.Function},
		{Object: engine.Object{Name: "order_items_add_to_total"}, Type: engine.Function},
	}, inv.Routines)
	require.Equal(t, []engine.Trigger{{Object: engine.Object{Name: "trg_order_items_after_insert"}, Table: "order_items"}}, inv.Triggers)
	require.Empty(t, inv.Events)

	// The server lists its databases, less its own and the templates.
	inspection, err = client.Inspect(ctx, server(srcHost, ""))
	require.NoError(t, err)
	var listed []string
	for _, db := range inspection.Databases {
		listed = append(listed, db.Name)
		if db.Name == src.Database {
			require.Equal(t, "UTF8", db.Charset)
			require.Positive(t, db.Size)
		}
	}
	require.Contains(t, listed, src.Database)
	require.NotContains(t, listed, "postgres")
	require.NotContains(t, listed, "template1")
}

// Rows of a partition or a child are its parents' rows too, so a guard is
// told of every table above one, and a backup remembers them.
func TestGuard_PartitionsAndChildren(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"))
	ctx := testContext(t, time.Minute)
	_, err := adminConn(t, srcHost, src.Database).Exec(ctx, `
		CREATE SCHEMA crm;
		CREATE TABLE crm.users (id int, region text, y int) PARTITION BY LIST (region);
		CREATE TABLE eu PARTITION OF crm.users FOR VALUES IN ('eu') PARTITION BY RANGE (y);
		CREATE TABLE eu_2026 PARTITION OF eu FOR VALUES FROM (2026) TO (2027);
		CREATE TABLE people (id int);
		CREATE TABLE staff (badge int) INHERITS (people);
		CREATE TABLE orders (id int)`)
	require.NoError(t, err)

	users, eu := engine.Object{Schema: "crm", Name: "users"}, engine.Object{Name: "eu"}
	want := map[string][]engine.Object{
		"crm.users": nil, "eu": {users}, "eu_2026": {users, eu}, "people": nil, "staff": {{Name: "people"}}, "orders": nil,
	}
	var parents map[string][]engine.Object
	guard := func(tables []siphon.GuardedTable) error {
		parents = map[string][]engine.Object{}
		for _, table := range tables {
			parents[table.String()] = table.Parents
		}
		return nil
	}
	client := newClient(t)
	dir := "/backups/guarded"
	backup, err := client.PrepareBackup(ctx, siphon.BackupRequest{From: src, Dir: dir, Guard: guard})
	require.NoError(t, err)
	defer func() { require.NoError(t, backup.Close()) }()
	compare := func() {
		t.Helper()
		require.Len(t, parents, len(want))
		for table, above := range want {
			require.ElementsMatch(t, above, parents[table], table)
		}
	}
	compare()
	_, err = backup.Run(ctx, nil)
	require.NoError(t, err)

	restore, err := client.PrepareRestore(ctx, siphon.RestoreRequest{
		Dir: dir, To: newDatabase(t, dstHost, conformance.Name(t, "dst")), Guard: guard,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, restore.Close()) }()
	compare()
}

func TestSession_Query(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop", "edge")
	client := newClient(t)
	ctx := testContext(t, time.Minute)
	query := func(sql string, readOnly bool, maxRows int) (*siphon.QueryResult, error) {
		return client.Query(ctx, siphon.QueryRequest{On: src, SQL: sql, ReadOnly: readOnly, MaxRows: maxRows})
	}

	// Values are the server's own text.
	result, err := query(`SELECT id, "select", bytea_col, ts, tags, emoji FROM "Odd Name-with spaces" ORDER BY id`, true, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"id", "select", "bytea_col", "ts", "tags", "emoji"}, result.Columns)
	require.Equal(t, []string{"1", "plain", `\x00ff10200d0a1a27225c`, "infinity", `{a,"b c","d,e"}`, "🦀 crab"}, result.Rows[0])
	require.Equal(t, []string{"2", "NULL", "NULL", "NULL", "NULL", "NULL"}, result.Rows[1])

	result, err = query("SELECT id FROM orders ORDER BY id", true, 3)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"1"}, {"2"}, {"3"}}, result.Rows)
	require.True(t, result.Truncated)

	// Read-only is the server's doing: a statement that reads as a SELECT
	// and writes is refused by it.
	_, err = query("SELECT nextval('orders_id_seq')", true, 0)
	require.ErrorContains(t, err, "read-only transaction")
	require.EqualValues(t, 400, number(t, src, "SELECT last_value FROM orders_id_seq"))

	// One statement at a time.
	_, err = query("SELECT 1; SELECT 2", false, 0)
	require.Error(t, err)

	result, err = query("DELETE FROM order_items WHERE id > 1190", false, 0)
	require.NoError(t, err)
	require.EqualValues(t, 10, result.Affected)
}

func TestSession_ReadOnlyQueryRefusedInATransaction(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop")
	ctx := testContext(t, time.Minute)
	link, err := connect.Direct(newRuntime(t), transport.New(newRuntime(t), transport.Options{})).
		Connect(ctx, src, engine.Need{Database: src.Database})
	require.NoError(t, err)
	defer func() { require.NoError(t, link.Close()) }()
	session, err := postgres.New().Open(ctx, link, src.Database)
	require.NoError(t, err)
	defer func() { require.NoError(t, session.Close()) }()

	_, err = session.Query(ctx, "BEGIN", engine.QueryOptions{Write: true})
	require.NoError(t, err)
	_, err = session.Query(ctx, "SELECT nextval('orders_id_seq')", engine.QueryOptions{ReadOnly: true})
	require.ErrorContains(t, err, "outside a transaction")
	_, err = session.Query(ctx, "ROLLBACK", engine.QueryOptions{Write: true})
	require.NoError(t, err)
	require.EqualValues(t, 400, number(t, src, "SELECT last_value FROM orders_id_seq"))

	// Outside one, it runs.
	result, err := session.Query(ctx, "SELECT 1", engine.QueryOptions{ReadOnly: true})
	require.NoError(t, err)
	require.Equal(t, [][]string{{"1"}}, result.Rows)
}

func TestTransfer_FilteredRowsLeaveForeignKeysUnchecked(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop")
	dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
	client := newClient(t)

	// Half the orders, all their items: a foreign key that cannot be checked.
	result := transfer(t, client, siphon.TransferRequest{
		From: src, To: siphon.ToDatabase{Target: dst},
		Rows: siphon.Rows{Where: map[string]string{"orders": "id > 200"}},
	})
	require.Contains(t, codes(result.Notices), postgres.NoticeKeysNotValid)
	require.EqualValues(t, 3, number(t, dst, "SELECT count(*) FROM pg_constraint WHERE contype = 'f' AND NOT convalidated"))
	require.EqualValues(t, 200, number(t, dst, "SELECT count(*) FROM orders"))
	// The query that read the rows set the sequence as pg_dump would have.
	require.EqualValues(t, 400, number(t, dst, "SELECT last_value FROM orders_id_seq"))
	require.EqualValues(t, 1, number(t, dst, "SELECT is_called::int FROM orders_id_seq"))
}

// foreignKeys is the foreign keys of a database, and whether each has been
// checked.
func foreignKeys(t *testing.T, on engine.Target) map[string]bool {
	t.Helper()
	keys := map[string]bool{}
	for _, row := range rows(t, adminConn(t, on.Address.Host, on.Database), "(SELECT conname::text, convalidated::text FROM pg_constraint WHERE contype = 'f') k") {
		keys[row[0]] = row[1] == "true"
	}
	return keys
}

// A key to a table that is left out must not cost the tables that move
// their primary keys, their indexes and the keys between them.
func TestTransfer_KeysToTablesLeftOut(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop")
	ctx := testContext(t, 5*time.Minute)
	_, err := adminConn(t, srcHost, src.Database).Exec(ctx, `
		COMMENT ON CONSTRAINT orders_customer_id_fkey ON orders IS 'who;
it''s for';
		CREATE SCHEMA audit;
		CREATE TABLE audit."Log. Entries" (id int PRIMARY KEY, day int, customer int CONSTRAINT "odd ""key""" REFERENCES customers);
		INSERT INTO audit."Log. Entries" VALUES (1, 1, 1);
		CREATE TABLE visits (day int, customer int CONSTRAINT visits_customer REFERENCES customers) PARTITION BY RANGE (day);
		CREATE TABLE visits_1 PARTITION OF visits FOR VALUES FROM (0) TO (10);
		INSERT INTO visits VALUES (1, 1)`)
	require.NoError(t, err)
	client := newClient(t)
	inside := map[string]bool{"order_items_order_id_fkey": true, "order_items_product_id_fkey": true}
	with := func(validated bool, outside ...string) map[string]bool {
		keys := map[string]bool{}
		for name := range inside {
			keys[name] = true
		}
		for _, name := range outside {
			keys[name] = validated
		}
		return keys
	}
	moved := []string{"products", "orders", "order_items", `audit."Log. Entries"`, "visits"}
	check := func(t *testing.T, dst engine.Target, want map[string]bool) {
		t.Helper()
		requireSame(t, src, dst, moved...)
		got := foreignKeys(t, dst)
		for name := range got {
			// A partitioned table's key has one of its own for a partition,
			// by a name that depends on the server's version.
			if strings.HasPrefix(name, "visits_") && name != "visits_customer" {
				delete(got, name)
			}
		}
		require.Equal(t, want, got)
		require.EqualValues(t, 4, number(t, dst, `SELECT count(*) FROM pg_constraint WHERE contype = 'p'
			AND conrelid IN ('products'::regclass, 'orders'::regclass, 'order_items'::regclass, 'audit."Log. Entries"'::regclass)`))
		require.EqualValues(t, 1, number(t, dst, "SELECT count(*) FROM pg_class WHERE relname = 'ix_orders_created_at'"))
	}
	left := siphon.Objects{Exclude: []string{"customers"}}
	all := []string{"orders_customer_id_fkey", `odd "key"`, "visits_customer"}
	comments := "SELECT count(*) FROM pg_description WHERE classoid = 'pg_constraint'::regclass AND description LIKE 'who;%'"

	for name, read := range map[string]engine.Read{"tables": nil, "snapshot": engine.Snapshot{}} {
		t.Run("missing/"+name, func(t *testing.T) {
			dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
			req := siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Selection: left, Read: read}
			result := transfer(t, client, req)
			require.Contains(t, codes(result.Notices), postgres.NoticeKeysOutside)
			check(t, dst, inside)
			require.Zero(t, number(t, dst, comments))
			// Again, over itself.
			transfer(t, client, req)
			check(t, dst, inside)
		})
	}

	// The destination has the table, with the rows, with others, or in a
	// shape the key cannot point at.
	for name, c := range map[string]struct {
		change string
		want   map[string]bool
	}{
		"same rows":  {want: with(true, all...)},
		"other rows": {change: "DELETE FROM customers WHERE id = 1", want: with(false, "orders_customer_id_fkey", `odd "key"`)},
		"no key":     {change: "ALTER TABLE customers DROP CONSTRAINT customers_pkey CASCADE", want: inside},
		"no column":  {change: "ALTER TABLE customers DROP COLUMN id CASCADE", want: inside},
		"a view":     {change: "ALTER TABLE customers RENAME TO people; CREATE VIEW customers AS SELECT * FROM people", want: inside},
	} {
		t.Run(name, func(t *testing.T) {
			dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
			transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Selection: siphon.Objects{Tables: []string{"customers"}}})
			_, err := adminConn(t, dstHost, dst.Database).Exec(ctx, c.change)
			require.NoError(t, err)
			transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Selection: left})
			if name == "other rows" && number(t, dst, "SELECT current_setting('server_version_num')::int / 10000") >= 18 {
				c.want = with(false, all...)
			}
			check(t, dst, c.want)
			require.EqualValues(t, len(c.want) > len(inside), number(t, dst, comments) == 1)
		})
	}

	t.Run("filtered rows", func(t *testing.T) {
		dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
		transfer(t, client, siphon.TransferRequest{
			From: src, To: siphon.ToDatabase{Target: dst},
			Selection: siphon.Objects{Exclude: []string{"customers", "visits*"}},
			Rows:      siphon.Rows{Where: map[string]string{"orders": "id > 200"}},
		})
		require.Equal(t, map[string]bool{"order_items_order_id_fkey": false, "order_items_product_id_fkey": false}, foreignKeys(t, dst))
	})

	t.Run("backup", func(t *testing.T) {
		dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
		dir := "/backups/keys"
		backup, err := client.PrepareBackup(ctx, siphon.BackupRequest{From: src, Dir: dir, Selection: left})
		require.NoError(t, err)
		_, err = backup.Run(ctx, nil)
		require.NoError(t, err)
		require.NoError(t, backup.Close())
		require.Contains(t, codes(backup.Notices), postgres.NoticeKeysOutside)
		restore, err := client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: dir, To: dst})
		require.NoError(t, err)
		defer func() { require.NoError(t, restore.Close()) }()
		_, err = restore.Run(ctx, nil)
		require.NoError(t, err)
		check(t, dst, inside)
	})
}

func TestTransfer_ARowFilterCannotWriteTheSource(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop")
	client := newClient(t)
	items := number(t, src, "SELECT count(*) FROM order_items")

	for name, c := range map[string]struct{ where, refusal string }{
		// Statements of its own after the rows, ending the read-only
		// transaction and switching the session back first: the rows go in
		// the extended protocol, which refuses several.
		"statements": {
			where: "1=1)) TO STDOUT; COMMIT; SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE; " +
				"COMMIT; DELETE FROM order_items; COPY (SELECT 1 WHERE (1=1",
			refusal: "cannot insert multiple commands",
		},
		// One statement that writes as it reads: the session is read-only.
		"function": {where: "nextval('orders_id_seq') > 0", refusal: "read-only transaction"},
	} {
		t.Run(name, func(t *testing.T) {
			dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
			ctx := testContext(t, 5*time.Minute)
			job, err := client.PrepareTransfer(ctx, siphon.TransferRequest{
				From: src, To: siphon.ToDatabase{Target: dst},
				Rows: siphon.Rows{Where: map[string]string{"orders": c.where}},
			})
			require.NoError(t, err)
			defer func() { require.NoError(t, job.Close()) }()
			_, err = job.Run(ctx, nil)
			require.ErrorContains(t, err, c.refusal)
			require.Equal(t, items, number(t, src, "SELECT count(*) FROM order_items"))
			require.EqualValues(t, 400, number(t, src, "SELECT last_value FROM orders_id_seq"))
		})
	}
}

func TestTransfer_ObjectsAndAwkwardData(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop", "objects", "edge")
	dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
	client := newClient(t)

	transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})
	requireSame(t, src, dst, shopAndMore...)
	// Again, over itself.
	transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})
	requireSame(t, src, dst, shopAndMore...)

	inv, err := client.Inspect(testContext(t, time.Minute), dst)
	require.NoError(t, err)
	require.Len(t, inv.Inventory.Views, 1)
	require.Len(t, inv.Inventory.Routines, 3)
	require.Len(t, inv.Inventory.Triggers, 1)
	// Identity sequences come along: an empty table goes on from where it
	// would have.
	require.EqualValues(t, 1000, number(t, dst, "SELECT nextval('empty_table_id_seq')"))
	require.EqualValues(t, 400, number(t, dst, "SELECT count(*) FROM order_totals"))
	require.Equal(t, number(t, src, "SELECT customer_spend(8)::bigint"), number(t, dst, "SELECT customer_spend(8)::bigint"))

	// The awkward rows, read by a query instead of pg_dump, come out the
	// same.
	odd := newDatabase(t, dstHost, conformance.Name(t, "odd"))
	transfer(t, client, siphon.TransferRequest{
		From: src, To: siphon.ToDatabase{Target: odd},
		Rows: siphon.Rows{Where: map[string]string{"Odd Name-with spaces": "id < 10"}},
	})
	requireSame(t, src, odd, `"Odd Name-with spaces"`)
}

func TestTransfer_ATableOthersDependOnIsNotDropped(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop", "objects")
	dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
	client := newClient(t)
	transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})

	// The view over orders stands in the way, and the error says what can
	// be done instead. Nothing is half done.
	ctx := testContext(t, 2*time.Minute)
	job, err := client.PrepareTransfer(ctx, siphon.TransferRequest{
		From: src, To: siphon.ToDatabase{Target: dst},
		Selection: siphon.Objects{Tables: []string{"orders", "order_items"}},
	})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	_, err = job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
	require.ErrorContains(t, err, "because other objects depend on it")
	require.ErrorContains(t, err, "a data-only move")
	require.NotContains(t, err.Error(), "CASCADE")
	requireSame(t, src, dst, shopAndMore[:4]...)

	// Which is so.
	transfer(t, client, siphon.TransferRequest{
		From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentDataReplace,
		Selection: siphon.Objects{Tables: []string{"orders", "order_items"}},
	})
}

func TestTransfer_RowsAloneSayTriggersFire(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop", "objects")
	dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
	client := newClient(t)
	structure := siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentStructure}
	transfer(t, client, structure)

	job, err := client.PrepareTransfer(testContext(t, time.Minute), siphon.TransferRequest{
		From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentDataReplace,
	})
	require.NoError(t, err)
	require.NoError(t, job.Close())
	require.Contains(t, codes(job.Notices), postgres.NoticeTriggersFire)
	at := map[string]int{}
	for i, step := range job.Steps {
		at[step.Covers.Table] = i
		require.False(t, step.Parallel)
	}
	require.Equal(t, postgres.PhaseClear, job.Steps[0].Phase)
	require.Len(t, job.Steps, 5)
	// Each table after those it refers to.
	require.Less(t, at["customers"], at["orders"])
	require.Less(t, at["orders"], at["order_items"])
	require.Less(t, at["products"], at["order_items"])
}

func TestTransfer_OnlyRoutines(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop", "objects")
	dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
	client := newClient(t)
	transfer(t, client, siphon.TransferRequest{
		From: src, To: siphon.ToDatabase{Target: dst},
		Selection: siphon.Only{Kinds: []siphon.ObjectKind{siphon.KindRoutines}},
	})
	inv, err := client.Inspect(testContext(t, time.Minute), dst)
	require.NoError(t, err)
	require.Len(t, inv.Inventory.Routines, 3)
	require.Empty(t, inv.Inventory.Tables)
	// The type the tables use is among what goes with routines.
	require.EqualValues(t, 1, number(t, dst, "SELECT count(*) FROM pg_type WHERE typname = 'order_status'"))
}

func TestTransfer_IntoAFileThatPsqlLoads(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop", "objects", "edge")
	dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
	client := newClient(t)
	file := filepath.Join(t.TempDir(), "dump.sql")
	transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToFile{Path: file}})

	dump, err := os.ReadFile(file)
	require.NoError(t, err)
	require.NotContains(t, string(dump), stackPassword)
	require.NotContains(t, string(dump), "SET transaction_timeout = 0;", "the header is fixed")

	// The file is whole: psql loads it into an empty database as it is.
	cmd := exec.CommandContext(testContext(t, 2*time.Minute), "psql", "--no-psqlrc", "--quiet",
		"--set=ON_ERROR_STOP=1", "--single-transaction", "--host="+dstHost, "--username="+stackUser,
		"--dbname="+dst.Database, "--file="+file)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+stackPassword)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	requireSame(t, src, dst, shopAndMore...)
}

func TestTransfer_ThroughTheSSHHost(t *testing.T) {
	state := os.Getenv("SIPHON_STACK_STATE")
	if state == "" {
		t.Skip("SIPHON_STACK_STATE is not set: run in the stack's tools container")
	}
	t.Parallel()
	for _, carrier := range []engine.SSHClient{engine.SSHProgram, engine.SSHBuiltin} {
		t.Run(string(carrier), func(t *testing.T) {
			src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop", "large")
			dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
			root, err := os.MkdirTemp("/tmp", "pg-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			rt := newRuntime(t)
			client := newClientWith(t, rt, connect.Direct(rt, transport.New(rt, transport.Options{TempDir: root})))

			remote := server("localhost", conformance.Name(t, "far"))
			remote.Name = "remote-pg"
			remote.Via = engine.SSHRoute{Host: "siphon-remote", ConfigFile: filepath.Join(state, "ssh", "config"), Client: carrier}
			remoteServer := remote
			remoteServer.Database = ""
			drop := func() {
				_, err := client.Query(context.Background(), siphon.QueryRequest{
					On: remoteServer, SQL: "DROP DATABASE IF EXISTS " + remote.Database + " WITH (FORCE)"})
				require.NoError(t, err)
			}
			drop()
			t.Cleanup(drop)

			// Into a database made behind the SSH host, then back out of it,
			// the large table in chunks each way.
			read := engine.PerTable{ChunkRows: 50_000}
			result := transfer(t, client, siphon.TransferRequest{
				From: src, To: siphon.ToDatabase{Target: remote, CreateDatabase: true}, Read: read, Jobs: 4,
			})
			require.Contains(t, codes(result.Notices), siphon.NoticeCreatedDatabase)
			result = transfer(t, client, siphon.TransferRequest{From: remote, To: siphon.ToDatabase{Target: dst}, Read: read, Jobs: 4})
			chunks := 0
			for _, step := range result.Steps {
				if step.Covers.Table == "events" && step.Chunk > 0 {
					chunks++
				}
			}
			require.Greater(t, chunks, 1)
			requireSame(t, src, dst, "customers", "orders", "order_items", "events")

			entries, err := os.ReadDir(root)
			require.NoError(t, err)
			require.Empty(t, entries, "socket directories left behind")
		})
	}
}

// sessionConnector stands in for the agent: each link is a socket whose
// connections it has logged in to the server itself, with a password the
// target does not hold. Its links are Preauthenticated, as the agent's.
type sessionConnector struct {
	mu    sync.Mutex
	needs []engine.Need
}

func (c *sessionConnector) Connect(_ context.Context, t engine.Target, need engine.Need) (engine.Link, error) {
	c.mu.Lock()
	c.needs = append(c.needs, need)
	c.mu.Unlock()
	dir, err := os.MkdirTemp("/tmp", "pgs-")
	if err != nil {
		return nil, err
	}
	name := need.ToolSocket
	if name == "" {
		name = "session"
	}
	path := filepath.Join(dir, name)
	ln, err := net.Listen("unix", path)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	address := net.JoinHostPort(t.Address.Host, "5432")
	go func() {
		defer close(done)
		login.Serve(ctx, ln, login.Postgres, login.Server{
			Dial: func(ctx context.Context) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", address)
			},
			User: stackUser, Password: []byte(stackPassword), Database: need.Database,
		}, nil)
	}()
	l := &sessionLink{path: path, close: func() error {
		cancel()
		<-done
		return os.RemoveAll(dir)
	}}
	if need.Tools {
		l.tools = engine.ToolAccess{Socket: path, Database: need.Database, Login: l.Login(), Tools: t.Tools}
	}
	return l, nil
}

type sessionLink struct {
	path  string
	tools engine.ToolAccess
	once  sync.Once
	close func() error
	err   error
}

func (l *sessionLink) Dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", l.path)
}
func (l *sessionLink) Login() engine.Login      { return engine.Login{Preauthenticated: true} }
func (l *sessionLink) Tools() engine.ToolAccess { return l.tools }
func (l *sessionLink) Diagnostic() string       { return "" }
func (l *sessionLink) Close() error {
	l.once.Do(func() { l.err = l.close() })
	return l.err
}

func TestTransfer_ThroughAnAgentSession(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, srcHost, conformance.Name(t, "src"), "shop", "objects")
	dst := newDatabase(t, dstHost, conformance.Name(t, "dst"))
	missing := conformance.Name(t, "new")
	dropDatabase(t, dstHost, missing)
	t.Cleanup(func() { dropDatabase(t, dstHost, missing) })
	connector := &sessionConnector{}
	client := newClientWith(t, newRuntime(t), connector)
	agentTarget := func(t engine.Target) engine.Target {
		t.Credential = engine.Secret{Entry: t.Address.Host}
		return t
	}

	inspection, err := client.Inspect(testContext(t, time.Minute), agentTarget(src))
	require.NoError(t, err)
	require.Len(t, inspection.Inventory.Tables, 4)

	req := siphon.TransferRequest{From: agentTarget(src), To: siphon.ToDatabase{Target: agentTarget(dst)}, Jobs: 4,
		Read: engine.PerTable{ChunkRows: 200}}
	job, err := client.PrepareTransfer(testContext(t, time.Minute), req)
	require.NoError(t, err)
	for _, step := range job.Steps {
		// Nothing to log in with: no password file is named.
		require.NotContains(t, strings.Join(step.Dump.Env, " "), "PGPASSFILE", step.Phase)
	}
	require.NoError(t, job.Close())
	transfer(t, client, req)
	requireSame(t, src, dst, shopAndMore[:4]...)

	// A database made on the server through a session for the server.
	created := agentTarget(server(dstHost, missing))
	transfer(t, client, siphon.TransferRequest{From: agentTarget(src), To: siphon.ToDatabase{Target: created, CreateDatabase: true}})
	requireSame(t, src, server(dstHost, missing), shopAndMore[:4]...)

	// The tools were served sockets by the name PostgreSQL's clients look
	// for.
	connector.mu.Lock()
	defer connector.mu.Unlock()
	served := 0
	for _, need := range connector.needs {
		if need.Tools {
			require.Equal(t, ".s.PGSQL.5432", need.ToolSocket)
			served++
		}
	}
	require.Positive(t, served)
}

func TestSession_CreateDatabaseSaysWhatItDidNotKeep(t *testing.T) {
	t.Parallel()
	name := conformance.Name(t, "new")
	dropDatabase(t, dstHost, name)
	t.Cleanup(func() { dropDatabase(t, dstHost, name) })
	rt := newRuntime(t)
	ctx := testContext(t, time.Minute)
	link, err := connect.Direct(rt, nil).Connect(ctx, server(dstHost, ""), engine.Need{})
	require.NoError(t, err)
	defer func() { _ = link.Close() }()
	session, err := postgres.New().Open(ctx, link, "")
	require.NoError(t, err)
	defer func() { _ = session.Close() }()

	notices, err := session.CreateDatabase(ctx, engine.Database{Name: name, Charset: "LATIN1", Collation: "no_such_collation"})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{postgres.NoticeCharsetNotKept, postgres.NoticeCollationNotKept}, codes(notices))
	databases, err := session.Databases(ctx)
	require.NoError(t, err)
	var names []string
	for _, db := range databases {
		names = append(names, db.Name)
	}
	require.Contains(t, names, name)

	_, err = session.CreateDatabase(ctx, engine.Database{Name: name})
	require.ErrorContains(t, err, "already exists")

	require.NoError(t, session.DropDatabase(ctx, name))
	require.ErrorContains(t, session.DropDatabase(ctx, name), "does not exist")
	require.ErrorContains(t, session.DropDatabase(ctx, "postgres"), "not a database to drop")
}

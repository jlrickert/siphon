//go:build integration

package postgres_test

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/postgres"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// shopAndMore are the shop's tables and the edge fixture's.
var shopAndMore = []string{"customers", "products", "orders", "order_items", `"Odd Name-with spaces"`, "empty_table"}

func TestSession_Inventory(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, pgSrc, "src", "shop", "objects", "edge")
	client := newClient(t)
	ctx := stacktest.Context(t)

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
	require.Equal(t, []engine.Trigger{{Object: engine.Object{Name: "trg_order_items_after_insert"}, Table: engine.Object{Name: "order_items"}}}, inv.Triggers)
	require.Empty(t, inv.Events)

	// The server lists its databases, less its own and the templates.
	inspection, err = client.Inspect(ctx, pgSrc.Target(""))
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
	src := newDatabase(t, pgSrc, "src")
	ctx := stacktest.Context(t)
	_, err := connection(t, src).Exec(ctx, `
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
	dir := filepath.Join(t.TempDir(), "guarded")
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
		Dir: dir, To: newDatabase(t, pgDst, "dst"), Guard: guard,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, restore.Close()) }()
	compare()
}

func TestSession_Query(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, pgSrc, "src", "shop", "edge")
	client := newClient(t)
	ctx := stacktest.Context(t)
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
	src := newDatabase(t, pgSrc, "src", "shop")
	ctx := stacktest.Context(t)
	session, err := open(t, src)
	require.NoError(t, err)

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
	src := newDatabase(t, pgSrc, "src", "shop")
	dst := newDatabase(t, pgDst, "dst")
	client := newClient(t)

	// Half the orders, all their items: a foreign key that cannot be checked.
	result := transfer(t, client, siphon.TransferRequest{
		From: src, To: siphon.ToDatabase{Target: dst},
		Rows: siphon.Rows{Where: map[string]string{"orders": "id > 200"}},
	})
	require.Contains(t, stacktest.Codes(result.Notices), postgres.NoticeKeysNotValid)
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
	for _, row := range rows(t, connection(t, on), "(SELECT conname::text, convalidated::text FROM pg_constraint WHERE contype = 'f') k") {
		keys[row[0]] = row[1] == "true"
	}
	return keys
}

// A key to a table that is left out must not cost the tables that move
// their primary keys, their indexes and the keys between them.
func TestTransfer_KeysToTablesLeftOut(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, pgSrc, "src", "shop")
	ctx := stacktest.Context(t)
	_, err := connection(t, src).Exec(ctx, `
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
			dst := newDatabase(t, pgDst, "dst")
			req := siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Selection: left, Read: read}
			result := transfer(t, client, req)
			require.Contains(t, stacktest.Codes(result.Notices), postgres.NoticeKeysOutside)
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
			dst := newDatabase(t, pgDst, "dst")
			transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Selection: siphon.Objects{Tables: []string{"customers"}}})
			_, err := connection(t, dst).Exec(ctx, c.change)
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
		dst := newDatabase(t, pgDst, "dst")
		transfer(t, client, siphon.TransferRequest{
			From: src, To: siphon.ToDatabase{Target: dst},
			Selection: siphon.Objects{Exclude: []string{"customers", "visits*"}},
			Rows:      siphon.Rows{Where: map[string]string{"orders": "id > 200"}},
		})
		require.Equal(t, map[string]bool{"order_items_order_id_fkey": false, "order_items_product_id_fkey": false}, foreignKeys(t, dst))
	})

	t.Run("backup", func(t *testing.T) {
		dst := newDatabase(t, pgDst, "dst")
		dir := filepath.Join(t.TempDir(), "keys")
		backup, err := client.PrepareBackup(ctx, siphon.BackupRequest{From: src, Dir: dir, Selection: left})
		require.NoError(t, err)
		_, err = backup.Run(ctx, nil)
		require.NoError(t, err)
		require.NoError(t, backup.Close())
		require.Contains(t, stacktest.Codes(backup.Notices), postgres.NoticeKeysOutside)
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
	src := newDatabase(t, pgSrc, "src", "shop")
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
			dst := newDatabase(t, pgDst, "dst")
			ctx := stacktest.Context(t)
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
	src := newDatabase(t, pgSrc, "src", "shop", "objects", "edge")
	dst := newDatabase(t, pgDst, "dst")
	client := newClient(t)

	transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})
	requireSame(t, src, dst, shopAndMore...)
	// Again, over itself.
	transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})
	requireSame(t, src, dst, shopAndMore...)

	inv, err := client.Inspect(stacktest.Context(t), dst)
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
	odd := newDatabase(t, pgDst, "odd")
	transfer(t, client, siphon.TransferRequest{
		From: src, To: siphon.ToDatabase{Target: odd},
		Rows: siphon.Rows{Where: map[string]string{"Odd Name-with spaces": "id < 10"}},
	})
	requireSame(t, src, odd, `"Odd Name-with spaces"`)
}

func TestTransfer_ATableOthersDependOnIsNotDropped(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, pgSrc, "src", "shop", "objects")
	dst := newDatabase(t, pgDst, "dst")
	client := newClient(t)
	transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})

	// The view over orders stands in the way, and the error says what can
	// be done instead. Nothing is half done.
	ctx := stacktest.Context(t)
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
	src := newDatabase(t, pgSrc, "src", "shop", "objects")
	dst := newDatabase(t, pgDst, "dst")
	client := newClient(t)
	structure := siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentStructure}
	transfer(t, client, structure)

	job, err := client.PrepareTransfer(stacktest.Context(t), siphon.TransferRequest{
		From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentDataReplace,
	})
	require.NoError(t, err)
	require.NoError(t, job.Close())
	require.Contains(t, stacktest.Codes(job.Notices), engine.NoticeTriggersFire)
	at := map[string]int{}
	for i, step := range job.Steps {
		at[step.Covers.Table.String()] = i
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
	src := newDatabase(t, pgSrc, "src", "shop", "objects")
	dst := newDatabase(t, pgDst, "dst")
	client := newClient(t)
	transfer(t, client, siphon.TransferRequest{
		From: src, To: siphon.ToDatabase{Target: dst},
		Selection: siphon.Only{Kinds: []siphon.ObjectKind{siphon.KindRoutines}},
	})
	inv, err := client.Inspect(stacktest.Context(t), dst)
	require.NoError(t, err)
	require.Len(t, inv.Inventory.Routines, 3)
	require.Empty(t, inv.Inventory.Tables)
	// The type the tables use is among what goes with routines.
	require.EqualValues(t, 1, number(t, dst, "SELECT count(*) FROM pg_type WHERE typname = 'order_status'"))
}

func TestTransfer_IntoAFileThatPsqlLoads(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, pgSrc, "src", "shop", "objects", "edge")
	dst := newDatabase(t, pgDst, "dst")
	client := newClient(t)
	file := filepath.Join(t.TempDir(), "dump.sql")
	transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToFile{Path: file}})

	dump, err := os.ReadFile(file)
	require.NoError(t, err)
	require.NotContains(t, string(dump), stacktest.Password)
	require.NotContains(t, string(dump), "SET transaction_timeout = 0;", "the header is fixed")

	// The file is whole: psql loads it into an empty database as it is.
	cmd := exec.CommandContext(stacktest.Context(t), "psql", "--no-psqlrc", "--quiet",
		"--set=ON_ERROR_STOP=1", "--single-transaction", "--host="+pgDst.Host, "--username="+stacktest.User,
		"--dbname="+dst.Database, "--file="+file)
	cmd.Env = append(os.Environ(), "PGPASSWORD="+stacktest.Password)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	requireSame(t, src, dst, shopAndMore...)
}

func TestSession_CreateDatabaseSaysWhatItDidNotKeep(t *testing.T) {
	t.Parallel()
	name := pgDst.Reserve(t, "new")
	ctx := stacktest.Context(t)
	session, err := open(t, pgDst.Target(""))
	require.NoError(t, err)

	notices, err := session.CreateDatabase(ctx, engine.Database{Name: name, Charset: "LATIN1", Collation: "no_such_collation"})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{engine.NoticeCharsetNotKept, engine.NoticeCollationNotKept}, stacktest.Codes(notices))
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

// A result cut short is stopped at the server, and the session goes on.
func TestSession_ReadsNoMoreThanAsked(t *testing.T) {
	t.Parallel()
	session, err := open(t, newDatabase(t, pgSrc, "db"))
	require.NoError(t, err)
	ctx := stacktest.Context(t)
	start := time.Now()
	for range 5 {
		// Not generate_series in FROM, which is all made before the first row.
		result, err := session.Query(ctx, "SELECT generate_series(1, 2000000000)", engine.QueryOptions{ReadOnly: true, MaxRows: 2})
		require.NoError(t, err)
		require.True(t, result.Truncated)
		require.Equal(t, [][]string{{"1"}, {"2"}}, result.Rows)
	}
	require.Less(t, time.Since(start), 20*time.Second)
	result, err := session.Query(ctx, "SHOW transaction_read_only", engine.QueryOptions{})
	require.NoError(t, err)
	require.Equal(t, [][]string{{"off"}}, result.Rows)
}

func TestOpen_AMissingDatabase(t *testing.T) {
	t.Parallel()
	_, err := open(t, pgDst.Target("t_no_such_database"))
	require.ErrorIs(t, err, engine.ErrNoSuchDatabase)
}

// Two databases of one server, and one database by two names of its host.
func TestSession_SameDatabase(t *testing.T) {
	t.Parallel()
	one := newDatabase(t, pgSrc, "one")
	addresses, err := net.DefaultResolver.LookupHost(stacktest.Context(t), pgSrc.Host)
	require.NoError(t, err)
	byAddress := one
	byAddress.Address.Host = addresses[0]
	elsewhere := pgDst.Target(pgDst.Database(t, "one"))
	session, err := open(t, one)
	require.NoError(t, err)
	for _, tt := range []struct {
		target engine.Target
		same   bool
	}{{one, true}, {byAddress, true}, {newDatabase(t, pgSrc, "other"), false}, {elsewhere, false}} {
		other, err := open(t, tt.target)
		require.NoError(t, err)
		same, err := session.SameDatabase(stacktest.Context(t), other)
		require.NoError(t, err)
		require.Equal(t, tt.same, same, tt.target.Address)
	}
}

// With ContinueOnError, a step that covers everything takes all that follows
// with it: rows must not go into the tables a failed drop left there.
func TestTransfer_ContinueOnError(t *testing.T) {
	t.Parallel()
	src, dst := newDatabase(t, pgSrc, "src", "shop"), newDatabase(t, pgDst, "dst")
	client := newClient(t)
	transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})
	ctx := stacktest.Context(t)
	again := siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, ContinueOnError: true}
	statuses := func(result *siphon.TransferResult) map[engine.Phase]map[engine.Status]int {
		out := map[engine.Phase]map[engine.Status]int{}
		for _, step := range result.Steps {
			if out[step.Phase] == nil {
				out[step.Phase] = map[engine.Status]int{}
			}
			out[step.Phase][step.Status]++
		}
		return out
	}

	// A table without its key, which would take the same rows twice, and
	// a view that keeps it from being dropped.
	_, err := connection(t, dst).Exec(ctx, "ALTER TABLE order_items DROP CONSTRAINT order_items_pkey; CREATE VIEW mine AS SELECT * FROM order_items")
	require.NoError(t, err)
	partial := again
	partial.Selection = siphon.Objects{Tables: []string{"order_items"}}
	result, err := stacktest.Transfer(t, client, partial)
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
	require.Equal(t, map[engine.Phase]map[engine.Status]int{
		postgres.PhaseDrop: {engine.StatusFailed: 1}, postgres.PhasePreData: {engine.StatusSkipped: 1},
		postgres.PhaseData: {engine.StatusSkipped: 1}, postgres.PhasePostData: {engine.StatusSkipped: 1},
	}, statuses(result))
	require.EqualValues(t, 1200, number(t, dst, "SELECT count(*) FROM order_items"))

	// Rows that cannot be read cost their table, and the others move.
	_, err = connection(t, dst).Exec(ctx, "DROP VIEW mine")
	require.NoError(t, err)
	again.Rows = siphon.Rows{Where: map[string]string{"customers": "1 / (id - id) = 1"}}
	result, err = stacktest.Transfer(t, client, again)
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
	require.Equal(t, map[engine.Status]int{engine.StatusFailed: 1, engine.StatusDone: 3}, statuses(result)[postgres.PhaseData])
	require.Zero(t, number(t, dst, "SELECT count(*) FROM customers"))
	requireSame(t, src, dst, "products", "orders", "order_items")
}

// A partition only the destination has goes with the table it is part of,
// so its rows are in the recovery backup.
func TestTransfer_RecoveryBackupOfPartitions(t *testing.T) {
	t.Parallel()
	src, dst := newDatabase(t, pgSrc, "src"), newDatabase(t, pgDst, "dst")
	ctx := stacktest.Context(t)
	_, err := connection(t, src).Exec(ctx, "CREATE TABLE visits (day int, who text); INSERT INTO visits VALUES (1, 'new')")
	require.NoError(t, err)
	_, err = connection(t, dst).Exec(ctx, `CREATE TABLE visits (day int, who text) PARTITION BY RANGE (day);
		CREATE TABLE visits_1 PARTITION OF visits FOR VALUES FROM (0) TO (10); INSERT INTO visits VALUES (1, 'old')`)
	require.NoError(t, err)
	client := newClient(t)
	result := transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, RecoveryDir: filepath.Join(t.TempDir(), "recovery")})
	require.Equal(t, [][]string{{"1", "new"}}, rows(t, connection(t, dst), "visits"))

	was := newDatabase(t, pgDst, "was")
	job, err := client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: result.Recovery.Dir, To: was})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	_, err = job.Run(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"1", "old"}}, rows(t, connection(t, was), "visits"))
}

// Rows are written the same whatever the source's database sets for whoever
// logs in, and a sequence goes on from where it was whether a column owns it
// or not.
func TestTransfer_ValuesAndSequences(t *testing.T) {
	t.Parallel()
	src, dst := newDatabase(t, pgSrc, "src"), newDatabase(t, pgDst, "dst")
	ctx := stacktest.Context(t)
	_, err := connection(t, src).Exec(ctx, `
		CREATE SCHEMA "Other";
		CREATE TABLE "Other".apart (id int PRIMARY KEY);
		CREATE TYPE size AS ENUM ('small', 'large');
		CREATE SEQUENCE tickets START 100;
		CREATE TABLE odd (
			id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, ticket bigint DEFAULT nextval('tickets'),
			at timestamptz, day date, span interval, ratio double precision, raw bytea, doc xml, rel regclass, tags text[],
			twice bigint GENERATED ALWAYS AS (ticket * 2) STORED);
		INSERT INTO odd (at, day, span, ratio, raw, doc, rel, tags) VALUES
			('2026-03-04 05:06:07.123456+09', '2026-03-04', '1 year 2 days -03:04:05', 0.1::float8 + 0.2, '\x005cff', 'two <b>nodes</b>', '"Other".apart', '{a,NULL,"b\\c"}'),
			('infinity', '0044-03-15 BC', '-1 day', 'NaN', '', NULL, 'odd', '{}'),
			(NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL);
		CREATE TABLE nothing ();
		INSERT INTO nothing DEFAULT VALUES;
		CREATE TABLE sizes (size size, n int) PARTITION BY HASH (size);
		CREATE TABLE sizes_0 PARTITION OF sizes FOR VALUES WITH (MODULUS 2, REMAINDER 0);
		CREATE TABLE sizes_1 PARTITION OF sizes FOR VALUES WITH (MODULUS 2, REMAINDER 1);
		INSERT INTO sizes VALUES ('small', 1), ('large', 2);
		SELECT lo_from_bytea(0, 'large');`)
	require.NoError(t, err)
	name := stacktest.PostgresIdent(src.Database)
	_, err = connection(t, src).Exec(ctx, `
		ALTER DATABASE `+name+` SET datestyle = 'SQL, DMY';
		ALTER DATABASE `+name+` SET intervalstyle = 'sql_standard';
		ALTER DATABASE `+name+` SET extra_float_digits = -5;
		ALTER DATABASE `+name+` SET timezone = 'Asia/Tokyo';
		ALTER DATABASE `+name+` SET search_path = "Other", public`)
	require.NoError(t, err)
	client := newClient(t)

	result := transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})
	require.Contains(t, stacktest.Codes(result.Notices), postgres.NoticeLargeObjects)
	const same = `SELECT id, ticket, at AT TIME ZONE 'UTC', day, span, ratio = 0.1::float8 + 0.2, raw, doc, rel::text, tags, twice FROM public.odd ORDER BY id`
	read := func(target engine.Target) [][]string {
		conn := connection(t, target)
		_, err := conn.Exec(ctx, "SET datestyle = ISO; SET intervalstyle = postgres; SET search_path = ''")
		require.NoError(t, err)
		return rows(t, conn, "("+strings.TrimSuffix(same, " ORDER BY id")+") o")
	}
	require.Equal(t, read(src), read(dst))
	require.EqualValues(t, 1, number(t, dst, "SELECT count(*) FROM nothing"))
	require.EqualValues(t, 3, number(t, dst, "SELECT sum(n) FROM sizes"))
	require.EqualValues(t, 4, number(t, dst, "SELECT nextval('odd_id_seq')"))
	require.EqualValues(t, 103, number(t, dst, "SELECT nextval('tickets')"))
}

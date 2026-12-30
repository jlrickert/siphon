//go:build integration

package mariadb_test

import (
	"bytes"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

// What only MariaDB has, or what the shared cases do not reach: the
// objects fixture's views, routines, a trigger and an event; awkward data
// (edge); a table big enough to split (large).

var (
	shopTables = []string{"customers", "order_items", "orders", "products"}
	edgeTables = []string{"empty_table", "odd name-with spaces"}
)

// definersNotSiphon counts what in database has a definer other than the
// user that loaded it.
func definersNotSiphon(t *testing.T, root *sql.DB, database string) int64 {
	t.Helper()
	var n int64
	for table, schema := range map[string]string{"ROUTINES": "ROUTINE_SCHEMA", "TRIGGERS": "TRIGGER_SCHEMA", "VIEWS": "TABLE_SCHEMA", "EVENTS": "EVENT_SCHEMA"} {
		n += queryInt(t, root, "SELECT COUNT(*) FROM information_schema."+table+" WHERE "+schema+" = ? AND DEFINER NOT LIKE 'siphon@%'", database)
	}
	return n
}

func TestTransfer_EverythingInParallel(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB := src.Database(t, "src", "shop", "objects", "edge", "large")
	dstDB := dst.Database(t, "dst")
	from, to := src.Target(srcDB), dst.Target(dstDB)

	req := siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to}, Jobs: 4, Read: engine.PerTable{ChunkRows: 50_000}}
	job, err := client.PrepareTransfer(stacktest.Context(t), req)
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	var mu sync.Mutex
	var events []engine.Event
	result, err := job.Run(stacktest.Context(t), func(e engine.Event) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	})
	stacktest.RequireDone(t, result, err)
	require.Positive(t, result.Bytes)

	// The large table moved as several chunks.
	chunks := 0
	for _, step := range result.Steps {
		if step.Covers.Table.Name == "events" && step.Chunk > 0 {
			chunks++
		}
	}
	require.Greater(t, chunks, 1)
	// Every step was reported starting and finishing once, and the last
	// event accounts for all of them.
	started, finished := map[int]int{}, map[int]int{}
	for _, e := range events {
		switch e.Kind {
		case engine.EventStarted:
			started[e.Step]++
		case engine.EventProgress:
			require.Equal(t, 1, started[e.Step], "progress after the start")
			require.Zero(t, finished[e.Step], "and before the end")
		case engine.EventFinished:
			finished[e.Step]++
		}
	}
	require.Len(t, started, len(result.Steps))
	require.Len(t, finished, len(result.Steps))
	last := events[len(events)-1]
	require.Equal(t, len(result.Steps), last.Finished)
	require.Equal(t, len(result.Steps), last.Total)

	root := dst.Root(t)
	tables := append(append(append([]string{}, shopTables...), edgeTables...), "events")
	require.Equal(t, checksums(t, src.Root(t), srcDB, tables...), checksums(t, root, dstDB, tables...))
	for _, table := range edgeTables {
		require.Equal(t, rows(t, client, from, table), rows(t, client, to, table), table)
	}
	require.EqualValues(t, 1000, queryInt(t, root, "SELECT AUTO_INCREMENT FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = 'empty_table'", dstDB))

	inspection, err := client.Inspect(stacktest.Context(t), to)
	require.NoError(t, err)
	require.Len(t, inspection.Inventory.Views, 2)
	require.Len(t, inspection.Inventory.Routines, 3)
	require.Len(t, inspection.Inventory.Triggers, 1)
	require.Len(t, inspection.Inventory.Events, 1)

	// Definitions belong to the user that loaded them, not the source's.
	require.Zero(t, definersNotSiphon(t, root, dstDB))
	// A routine's body arrives as written: the client would drop its
	// comments if it were not told to keep them.
	require.EqualValues(t, 1, queryInt(t, root, `SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = ?
		AND ROUTINE_NAME = 'cancel_order' AND ROUTINE_DEFINITION LIKE '%-- only an open order can be cancelled%'
		AND ROUTINE_DEFINITION LIKE '%/* shipped ones stay */%'`, dstDB))

	// Again, over itself.
	result, err = stacktest.Transfer(t, client, req)
	stacktest.RequireDone(t, result, err)
	require.Equal(t, checksums(t, src.Root(t), srcDB, tables...), checksums(t, root, dstDB, tables...))
}

func TestTransfer_Snapshot(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB := src.Database(t, "src", "shop", "objects")
	dstDB := dst.Database(t, "dst")
	from, to := src.Target(srcDB), dst.Target(dstDB)

	result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to}, Read: engine.Snapshot{}, Jobs: 8})
	stacktest.RequireDone(t, result, err)
	require.Len(t, result.Steps, 1)
	require.Equal(t, 1, result.Jobs)
	require.Equal(t, checksums(t, src.Root(t), srcDB, shopTables...), checksums(t, dst.Root(t), dstDB, shopTables...))

	inspection, err := client.Inspect(stacktest.Context(t), to)
	require.NoError(t, err)
	require.Len(t, inspection.Inventory.Views, 2)
	require.Len(t, inspection.Inventory.Routines, 3)
	require.Len(t, inspection.Inventory.Triggers, 1)
	require.Len(t, inspection.Inventory.Events, 1)
	require.Zero(t, definersNotSiphon(t, dst.Root(t), dstDB))
}

func TestTransfer_IntoAFileInLoadOrder(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	from := src.Target(src.Database(t, "src", "shop", "objects", "edge"))
	file := filepath.Join(t.TempDir(), "shop.sql.zst")

	result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToFile{Path: file},
		Selection: siphon.Objects{Exclude: []string{"empty_table"}}})
	stacktest.RequireDone(t, result, err)

	info, err := os.Stat(file)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	compressed, err := os.ReadFile(file)
	require.NoError(t, err)
	reader, err := zstd.NewReader(bytes.NewReader(compressed))
	require.NoError(t, err)
	defer reader.Close()
	raw, err := io.ReadAll(reader)
	require.NoError(t, err)
	dump := string(raw)
	require.EqualValues(t, len(raw), result.Bytes)

	// In load order, with every kind of object and no definers.
	positions := []int{
		strings.Index(dump, "CREATE TABLE `orders`"),
		strings.Index(dump, "INSERT INTO `orders`"),
		strings.Index(dump, "TRIGGER trg_order_items_after_insert"),
		strings.Index(dump, "PROCEDURE `cancel_order`"),
		strings.Index(dump, "EVENT `ev_cancel_stale_orders`"),
		strings.Index(dump, "VIEW `order_totals` AS select"),
	}
	for i, position := range positions {
		require.GreaterOrEqual(t, position, 0, "object %d is missing", i)
		if i > 0 {
			require.Greater(t, position, positions[i-1], "object %d is out of order", i)
		}
	}
	for line := range strings.SplitSeq(dump, "\n") {
		if strings.HasPrefix(line, "CREATE") || strings.HasPrefix(line, "/*!") {
			require.NotContains(t, line, "DEFINER=`")
		}
	}
	require.NotContains(t, dump, "CREATE TABLE `empty_table`")
	require.NotContains(t, dump, stacktest.Password)
	// The word in data comes through as it was.
	require.Contains(t, dump, "DEFINER=`root`@`%` looks like a clause")
}

// A view that calls a function cannot be created before the function, and
// a dump first makes a stand-in for every view. A view load that fails
// must not leave those behind: they exist and return a row of constants.
func TestTransfer_ViewsAndRoutinesApart(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB := src.Database(t, "src", "shop", "objects")
	dstDB := dst.Database(t, "dst")
	from, to := src.Target(srcDB), dst.Target(dstDB)
	root := dst.Root(t)
	standIns := "SELECT COUNT(*) FROM information_schema.VIEWS WHERE TABLE_SCHEMA = ? AND VIEW_DEFINITION NOT LIKE '% from %'"

	// Tables and views, and not the functions the views call.
	result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to},
		Selection: siphon.Objects{Tables: []string{"/./"}}})
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
	require.Contains(t, stacktest.Codes(result.Notices), mariadb.NoticeFunctionsMissing)
	for _, n := range result.Notices {
		if n.Code == mariadb.NoticeFunctionsMissing {
			require.Contains(t, n.Text, "call stored functions (customer_spend)")
		}
	}
	require.Zero(t, queryInt(t, root, standIns, dstDB))

	// Each kind on its own, routines first.
	for _, kind := range []siphon.ObjectKind{siphon.KindRoutines, siphon.KindViews} {
		result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to},
			Selection: siphon.Only{Kinds: []siphon.ObjectKind{kind}}})
		stacktest.RequireDone(t, result, err)
	}
	require.Zero(t, queryInt(t, root, standIns, dstDB))
	require.EqualValues(t, 2, queryInt(t, root, "SELECT COUNT(*) FROM information_schema.VIEWS WHERE TABLE_SCHEMA = ?", dstDB))
	srcConn, dstConn := src.Open(t, stacktest.User, stacktest.Password, srcDB), dst.Open(t, stacktest.User, stacktest.Password, dstDB)
	for _, query := range []string{"SELECT ROUND(SUM(spend) * 100) FROM customer_spending", "SELECT ROUND(open_order_total() * 100)"} {
		require.Equal(t, queryInt(t, srcConn, query), queryInt(t, dstConn, query), query)
	}
}

func TestTransfer_RowsOnly(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB := src.Database(t, "src", "shop", "objects")
	dstDB := dst.Database(t, "dst")
	from, to := src.Target(srcDB), dst.Target(dstDB)
	result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to}})
	stacktest.RequireDone(t, result, err)
	db := dst.Open(t, stacktest.User, stacktest.Password, dstDB)
	stacktest.Exec(t, db, "ALTER TABLE customers ADD COLUMN note varchar(20) NOT NULL DEFAULT 'kept'", "DELETE FROM order_items WHERE id > 10")

	// Rows are replaced; the destination's own definition of the table
	// stays. order_items has a trigger, there as at the source, which
	// fires as its rows load.
	selection := siphon.Objects{Tables: []string{"customers", "order_items"}}
	result, err = stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to},
		Selection: selection, Content: engine.ContentDataReplace})
	stacktest.RequireDone(t, result, err)
	require.Contains(t, stacktest.Codes(result.Notices), engine.NoticeTriggersFire)
	require.EqualValues(t, 50, queryInt(t, db, "SELECT COUNT(*) FROM customers WHERE note = 'kept'"))
	require.EqualValues(t, 1200, queryInt(t, db, "SELECT COUNT(*) FROM order_items"))

	// Appending rows that are there fails, and the error names the problem
	// without quoting the rows.
	result, err = stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to},
		Selection: selection, Content: engine.ContentDataAppend, ContinueOnError: true})
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
	failed := 0
	for _, step := range result.Steps {
		if step.Status != engine.StatusFailed {
			continue
		}
		failed++
		require.ErrorContains(t, step.Err, "Duplicate entry")
		require.NotContains(t, step.Err.Error(), "INSERT INTO")
		require.NotContains(t, step.Err.Error(), "example.com")
	}
	require.Equal(t, 2, failed)
	require.EqualValues(t, 1200, queryInt(t, db, "SELECT COUNT(*) FROM order_items"))

	// Appending only what is missing works.
	stacktest.Exec(t, db, "DELETE FROM order_items WHERE id > 10")
	result, err = stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to},
		Selection: siphon.Objects{Tables: []string{"order_items"}}, Content: engine.ContentDataAppend,
		Rows: siphon.Rows{Where: map[string]string{"order_items": "id > 10"}}})
	stacktest.RequireDone(t, result, err)
	require.EqualValues(t, 1200, queryInt(t, db, "SELECT COUNT(*) FROM order_items"))
}

// With KeepDefiner the definers stay as they were, which only a user who
// may name any definer can load.
func TestTransfer_KeepDefiner(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB := src.Database(t, "src", "shop", "objects")
	dstDB := dst.Database(t, "dst")
	from := src.Target(srcDB)
	to := dst.Target(dstDB)
	to.User, to.Credential = "root", engine.Password{Value: stacktest.MariaRoot}

	result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to}, KeepDefiner: true})
	stacktest.RequireDone(t, result, err)
	definers := func(db *sql.DB, database string) []string {
		return stacktest.MariaColumn(t, db, `SELECT CONCAT(ROUTINE_NAME, ' ', DEFINER) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = ?
			UNION ALL SELECT CONCAT(TABLE_NAME, ' ', DEFINER) FROM information_schema.VIEWS WHERE TABLE_SCHEMA = ?
			UNION ALL SELECT CONCAT(TRIGGER_NAME, ' ', DEFINER) FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = ?
			UNION ALL SELECT CONCAT(EVENT_NAME, ' ', DEFINER) FROM information_schema.EVENTS WHERE EVENT_SCHEMA = ?
			ORDER BY 1`, database, database, database, database)
	}
	want := definers(src.Root(t), srcDB)
	require.Len(t, want, 7)
	require.Equal(t, want, definers(dst.Root(t), dstDB))
	for _, d := range want {
		require.True(t, strings.HasSuffix(d, " root@%"), d)
	}
}

// Triggers without tables in a snapshot name no table but their own. A
// dump that names none reads every table, and writes the triggers of
// each, the ones left out too. Routines still come along.
func TestTransfer_SnapshotOfSomeTriggers(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB := src.Database(t, "src", "shop", "objects")
	stacktest.Exec(t, src.Open(t, "root", stacktest.MariaRoot, srcDB),
		"CREATE TRIGGER trg_customers_before_insert BEFORE INSERT ON customers FOR EACH ROW SET NEW.email = LOWER(NEW.email)")
	dstDB := dst.Database(t, "dst", "shop")
	from, to := src.Target(srcDB), dst.Target(dstDB)

	result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to}, Read: engine.Snapshot{},
		Selection: siphon.Only{Kinds: []siphon.ObjectKind{siphon.KindTriggers, siphon.KindRoutines}, Exclude: []string{"order_items"}}})
	stacktest.RequireDone(t, result, err)
	require.Equal(t, []string{"trg_customers_before_insert"},
		stacktest.MariaColumn(t, dst.Root(t), "SELECT TRIGGER_NAME FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = ?", dstDB))
	require.EqualValues(t, 3, queryInt(t, dst.Root(t), "SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = ?", dstDB))
	// No table was made again or written to.
	require.Equal(t, checksums(t, src.Root(t), srcDB, shopTables...), checksums(t, dst.Root(t), dstDB, shopTables...))
}

// A view's dump drops a table of its name, rows and all, so the table is in
// the recovery backup.
func TestTransfer_RecoveryBackupOfATableAViewReplaces(t *testing.T) {
	t.Parallel()
	srcDB, dstDB, wasDB := src.Database(t, "src"), dst.Database(t, "dst"), dst.Database(t, "was")
	open := func(srv stacktest.Maria, name string) *sql.DB {
		return srv.Open(t, stacktest.User, stacktest.Password, name)
	}
	stacktest.Exec(t, open(src, srcDB), "CREATE TABLE t (id INT PRIMARY KEY)", "CREATE VIEW totals AS SELECT COUNT(*) AS n FROM t")
	stacktest.Exec(t, open(dst, dstDB), "CREATE TABLE totals (id INT PRIMARY KEY)", "INSERT INTO totals VALUES (7)")
	client := newClient(t)
	result, err := stacktest.Transfer(t, client, siphon.TransferRequest{
		From: src.Target(srcDB), To: siphon.ToDatabase{Target: dst.Target(dstDB)}, RecoveryDir: filepath.Join(t.TempDir(), "recovery"),
	})
	stacktest.RequireDone(t, result, err)
	require.Equal(t, []string{"0"}, stacktest.MariaColumn(t, open(dst, dstDB), "SELECT n FROM totals"))

	job, err := client.PrepareRestore(stacktest.Context(t), siphon.RestoreRequest{Dir: result.Recovery.Dir, To: dst.Target(wasDB)})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	_, err = job.Run(stacktest.Context(t), nil)
	require.NoError(t, err)
	require.Equal(t, []string{"7"}, stacktest.MariaColumn(t, open(dst, wasDB), "SELECT id FROM totals"))
}

// A view whose table is gone breaks the dump tool. The backup taken before
// something is replaced leaves it out and says so, so what is broken can be
// put right; one that is asked for fails unless it may leave it out.
func TestTransfer_RecoveryBackupOfWhatIsBroken(t *testing.T) {
	t.Parallel()
	fixture := []string{"CREATE TABLE t (id INT PRIMARY KEY)", "INSERT INTO t VALUES (1), (2)", "CREATE TABLE u (id INT PRIMARY KEY)",
		"CREATE VIEW totals AS SELECT COUNT(*) AS n FROM t", "CREATE VIEW twice AS SELECT n * 2 AS n FROM totals", "CREATE VIEW ofu AS SELECT id FROM u"}
	for _, srv := range []stacktest.Maria{src, dst} {
		t.Run(srv.Host, func(t *testing.T) {
			t.Parallel()
			fromDB, toDB := srv.Database(t, "from"), srv.Database(t, "to")
			open := func(name string) *sql.DB { return srv.Open(t, stacktest.User, stacktest.Password, name) }
			stacktest.Exec(t, open(fromDB), fixture...)
			to := open(toDB)
			stacktest.Exec(t, to, fixture...)
			client := newClient(t)

			backup := func(name string, change func(*siphon.BackupRequest)) (*siphon.BackupResult, error) {
				req := siphon.BackupRequest{From: srv.Target(toDB), Dir: filepath.Join(t.TempDir(), name)}
				change(&req)
				job, err := client.PrepareBackup(stacktest.Context(t), req)
				require.NoError(t, err)
				defer func() { require.NoError(t, job.Close()) }()
				return job.Run(stacktest.Context(t), nil)
			}
			good, err := backup("good", func(r *siphon.BackupRequest) { r.SkipBroken = true })
			require.NoError(t, err)
			require.False(t, good.Manifest.Partial)
			require.NotContains(t, stacktest.Codes(good.Notices), siphon.NoticeBrokenViews)

			stacktest.Exec(t, to, "DROP TABLE t")
			_, err = backup("asked", func(*siphon.BackupRequest) {})
			require.ErrorIs(t, err, siphon.ErrBackupFailed)
			for name, read := range map[string]engine.Read{"tables": engine.PerTable{}, "snapshot": engine.Snapshot{}} {
				left, err := backup(name, func(r *siphon.BackupRequest) { r.SkipBroken, r.Read = true, read })
				require.NoError(t, err, name)
				require.True(t, left.Manifest.Partial, name)
				i := slices.IndexFunc(left.Notices, func(n engine.Notice) bool { return n.Code == siphon.NoticeBrokenViews })
				require.GreaterOrEqual(t, i, 0, name)
				require.Contains(t, left.Notices[i].Text, "totals, twice", name)
				require.NotContains(t, left.Notices[i].Text, "ofu", name)
			}

			result, err := stacktest.Transfer(t, client, siphon.TransferRequest{
				From: srv.Target(fromDB), To: siphon.ToDatabase{Target: srv.Target(toDB)}, RecoveryDir: filepath.Join(t.TempDir(), "recovery"),
			})
			stacktest.RequireDone(t, result, err)
			require.NotNil(t, result.Recovery)
			require.Contains(t, stacktest.Codes(result.Recovery.Notices), siphon.NoticeBrokenViews)
			require.Equal(t, []string{"4"}, stacktest.MariaColumn(t, to, "SELECT n FROM twice"))

			// Nothing is left but views that do not work.
			stacktest.Exec(t, to, "DROP TABLE t, u")
			for name, read := range map[string]engine.Read{"none, by table": engine.PerTable{}, "none, in a snapshot": engine.Snapshot{}} {
				_, err := backup(name, func(r *siphon.BackupRequest) { r.SkipBroken, r.Read = true, read })
				require.NoError(t, err, name)
			}
			result, err = stacktest.Transfer(t, client, siphon.TransferRequest{
				From: srv.Target(fromDB), To: siphon.ToDatabase{Target: srv.Target(toDB)}, RecoveryDir: filepath.Join(t.TempDir(), "recovery"),
			})
			stacktest.RequireDone(t, result, err)
			require.Equal(t, []string{"4"}, stacktest.MariaColumn(t, to, "SELECT n FROM twice"))
		})
	}
}

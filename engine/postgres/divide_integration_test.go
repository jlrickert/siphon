//go:build integration

package postgres_test

import (
	_ "embed"
	"path/filepath"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/postgres"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

//go:embed testdata/parts.sql
var partsSQL string

// restorePart restores sel of dir into dst and requires every step done.
func restorePart(t *testing.T, client *siphon.Client, dir string, dst engine.Target, sel siphon.Selection) *siphon.RestoreResult {
	t.Helper()
	ctx := stacktest.Context(t)
	job, err := client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: dir, To: dst, Selection: sel, Force: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	result, err := job.Run(ctx, nil)
	require.NoError(t, err)
	return result
}

// has lists what a database has of what is asked for, by name: relations,
// routines and types.
func has(t *testing.T, on engine.Target, names ...string) []string {
	t.Helper()
	rows, err := connection(t, on).Query(stacktest.Context(t), `
		SELECT n FROM unnest($1::text[]) n
		WHERE to_regclass(n) IS NOT NULL OR to_regtype(n) IS NOT NULL OR EXISTS (SELECT 1 FROM pg_proc WHERE proname = n)
			OR EXISTS (SELECT 1 FROM pg_policy WHERE polname = n) OR EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = n)
			OR EXISTS (SELECT 1 FROM pg_constraint WHERE conname = n)
			OR EXISTS (SELECT 1 FROM pg_statistic_ext WHERE stxname = n)
		ORDER BY 1`, names)
	require.NoError(t, err)
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		out = append(out, name)
	}
	require.NoError(t, rows.Err())
	return out
}

// Part of a backup of everything is restored: all but a table, and some
// tables alone, into an empty database and over what is there.
func TestRestore_PartOfABackup(t *testing.T) {
	t.Parallel()
	t.Run("into the older release", func(t *testing.T) { restoreParts(t, pgSrc, pgDst) })
	t.Run("into the newer release", func(t *testing.T) { restoreParts(t, pgDst, pgSrc) })
}

func restoreParts(t *testing.T, from, to stacktest.Postgres) {
	t.Parallel()
	client := newClient(t)
	src := newDatabase(t, from, "src")
	execute(t, src, partsSQL)
	dir := filepath.Join(t.TempDir(), "backup")
	job, err := client.PrepareBackup(stacktest.Context(t), siphon.BackupRequest{From: src, Dir: dir, Read: engine.PerTable{ChunkRows: 60}})
	require.NoError(t, err)
	backup, err := job.Run(stacktest.Context(t), nil)
	require.NoError(t, err)
	require.NoError(t, job.Close())
	require.False(t, backup.Manifest.WholeOnly())
	without := siphon.Objects{Exclude: []string{"customers"}}
	uses := []string{"big_orders", "customer_of", "grouped", "mails", "order_totals", "own", "wipe"}
	own := []string{"customers", "customers_email_key", "customers_id_seq", "customers_secret", "customers_touch", "customer_stats"}

	t.Run("all but a table", func(t *testing.T) {
		t.Parallel()
		dst := newDatabase(t, to, "dst")
		check := func(result *siphon.RestoreResult) {
			t.Helper()
			require.Empty(t, has(t, dst, append(uses, own...)...))
			require.Empty(t, has(t, dst, "orders_customer_id_fkey"))
			rest := []string{"close_all", "ev", "kid", "orders_state", "orders_touch", "plain_orders", "price", "shared_seq", "status", "tidy", "total_of"}
			require.Equal(t, rest, has(t, dst, rest...))
			requireSame(t, src, dst, "orders", `audit."Odd; Type: TABLE"`, "ev", "kid")
			require.EqualValues(t, 221, number(t, dst, "SELECT nextval('shared_seq')"))
			require.EqualValues(t, 201, number(t, dst, "SELECT nextval('orders_id_seq')"))
			var said []string
			for _, notice := range result.Notices {
				if notice.Code == postgres.NoticeNeedsLeftOut {
					said = append(said, notice.Subject)
				}
			}
			require.Equal(t, []string{"a fk constraint of orders, a policy of orders, function customer_of, function wipe, materialized view mails, view big_orders, view grouped, view order_totals"}, said)
		}
		check(restorePart(t, client, dir, dst, without))
		check(restorePart(t, client, dir, dst, without))
	})

	t.Run("beside a table of that name", func(t *testing.T) {
		t.Parallel()
		dst := newDatabase(t, to, "dst")
		execute(t, dst, partsSQL+`
			INSERT INTO customers (email) VALUES ('new@example.com'); UPDATE customers SET secret = 'here';
			ALTER TABLE customers ADD kept status; SELECT setval('customers_id_seq', 900); SELECT setval('shared_seq', 1000);`)
		restorePart(t, client, dir, dst, without)
		// The table is as it was, with what is its own.
		require.EqualValues(t, 21, number(t, dst, "SELECT count(*) FROM customers WHERE secret = 'here'"))
		require.EqualValues(t, 901, number(t, dst, "SELECT nextval('customers_id_seq')"))
		require.EqualValues(t, 1001, number(t, dst, "SELECT nextval('shared_seq')"))
		all := append(append([]string{}, own...), uses...)
		require.ElementsMatch(t, all, has(t, dst, all...))
		requireSame(t, src, dst, "orders", "ev")
		require.EqualValues(t, 200, number(t, dst, "SELECT count(*) FROM order_totals"))
		require.EqualValues(t, 21, number(t, dst, "SELECT count(*) FROM mails"))
	})

	t.Run("some tables", func(t *testing.T) {
		t.Parallel()
		dst := newDatabase(t, to, "dst")
		for range 2 {
			restorePart(t, client, dir, dst, siphon.Objects{Tables: []string{"orders", "ev"}})
			requireSame(t, src, dst, "orders", "ev", "ev_1")
			come := []string{"ev_2", "ev_2_pkey", "orders_state", "orders_touch", "price", "status", "touch"}
			require.Equal(t, come, has(t, dst, come...))
			require.Empty(t, has(t, dst, append([]string{"plain_orders", "tidy", "kid", "citext", "close_all", "total_of"}, append(uses, own...)...)...))
			require.EqualValues(t, 201, number(t, dst, "SELECT nextval('orders_id_seq')"))
			require.GreaterOrEqual(t, number(t, dst, "SELECT nextval('shared_seq')"), int64(221))
		}
	})

	t.Run("a table that needs an extension, with views", func(t *testing.T) {
		t.Parallel()
		dst := newDatabase(t, to, "dst")
		restorePart(t, client, dir, dst, siphon.Objects{Tables: []string{"customers"}, Views: siphon.IncludeYes, Exclude: []string{"grouped"}})
		requireSame(t, src, dst, "customers", "mails")
		require.Equal(t, []string{"customers", "customers_id_seq", "mails"}, has(t, dst, "customers", "customers_id_seq", "mails", "orders", "order_totals", "plain_orders", "grouped"))
	})

	t.Run("without views, routines and triggers", func(t *testing.T) {
		t.Parallel()
		dst := newDatabase(t, to, "dst")
		restorePart(t, client, dir, dst, siphon.Objects{Views: siphon.IncludeNo, Routines: siphon.IncludeNo, Triggers: siphon.IncludeNo})
		requireSame(t, src, dst, "customers", "orders", "ev", "kid")
		require.Equal(t, []string{"customers_secret", "own", "status"}, has(t, dst, "customers_secret", "own", "status",
			"orders_touch", "touch", "tidy", "mails", "plain_orders", "order_totals"))
	})

	t.Run("refusals", func(t *testing.T) {
		t.Parallel()
		dst := newDatabase(t, to, "dst")
		prepare := func(req siphon.RestoreRequest) error {
			req.Dir, req.To = dir, dst
			job, err := client.PrepareRestore(stacktest.Context(t), req)
			if err == nil {
				require.NoError(t, job.Close())
			}
			return err
		}
		require.ErrorIs(t, prepare(siphon.RestoreRequest{Selection: siphon.Only{Kinds: []siphon.ObjectKind{siphon.KindViews}}}), siphon.ErrRestoreWhole)
		// A guard is asked about the tables that are restored alone.
		var asked []string
		guard := func(tables []siphon.GuardedTable) error {
			asked = nil
			for _, table := range tables {
				asked = append(asked, table.String())
			}
			return nil
		}
		require.NoError(t, prepare(siphon.RestoreRequest{Selection: without, Guard: guard}))
		require.Equal(t, []string{"audit.Odd; Type: TABLE", "ev", "ev_1", "ev_2", "kid", "orders", "par"}, asked)
	})
}

// A partition's keys are part of its partitioned table's, and cannot be
// removed by themselves: everything is replaced all the same, also in a
// database whose tables have changed since.
func TestReplace_KeysOfPartitions(t *testing.T) {
	t.Parallel()
	const tables = `
		CREATE TABLE owners (id int PRIMARY KEY);
		CREATE TABLE ev (id int, y int, "o ""w" int REFERENCES owners, PRIMARY KEY (id, y), CONSTRAINT "once;
only" UNIQUE (y, id)) PARTITION BY RANGE (y);
		CREATE INDEX ev_owner ON ev ("o ""w");
		CREATE TABLE ev_1 PARTITION OF ev FOR VALUES FROM (0) TO (10);
		CREATE TABLE ev_2 PARTITION OF ev FOR VALUES FROM (10) TO (20) PARTITION BY RANGE (id);
		CREATE TABLE ev_2a PARTITION OF ev_2 FOR VALUES FROM (0) TO (100);
		CREATE TABLE seen (id int, y int, FOREIGN KEY (id, y) REFERENCES ev);
		INSERT INTO owners VALUES (1);
		INSERT INTO ev SELECT g, g, 1 FROM generate_series(0, 19) g;
		INSERT INTO seen VALUES (3, 3), (12, 12);`
	const changed = `
		DELETE FROM seen; DELETE FROM ev WHERE y < 15; ALTER TABLE ev DROP COLUMN "o ""w";`
	const parts = `
		DROP TABLE seen; DROP TABLE ev_2; ALTER TABLE ev DETACH PARTITION ev_1; ALTER TABLE ev_1 DROP CONSTRAINT ev_1_pkey, DROP "o ""w";`
	names := []string{"owners", "ev", "ev_1", "ev_2a", "seen"}
	client := newClient(t)
	for name, read := range map[string]engine.Read{"table by table": nil, "snapshot": engine.Snapshot{}} {
		for release, on := range map[string]stacktest.Postgres{"newer": pgSrc, "older": pgDst} {
			t.Run(name+", on the "+release+" release", func(t *testing.T) {
				t.Parallel()
				src := newDatabase(t, on, "src")
				execute(t, src, tables)
				dir := filepath.Join(t.TempDir(), "backup")
				job, err := client.PrepareBackup(stacktest.Context(t), siphon.BackupRequest{From: src, Dir: dir, Read: read})
				require.NoError(t, err)
				defer func() { require.NoError(t, job.Close()) }()
				_, err = job.Run(stacktest.Context(t), nil)
				require.NoError(t, err)

				dst := newDatabase(t, on, "dst")
				execute(t, dst, tables)
				for _, change := range []string{"", changed, parts, "DROP TABLE seen, ev, owners;"} {
					execute(t, dst, change)
					restorePart(t, client, dir, dst, nil)
					requireSame(t, src, dst, names...)
					require.EqualValues(t, 4, number(t, dst, "SELECT count(*) FROM pg_constraint WHERE contype = 'p' AND conrelid::regclass::text LIKE 'ev%'"))

					execute(t, dst, change)
					transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Read: read})
					requireSame(t, src, dst, names...)
				}
			})
		}
	}
}

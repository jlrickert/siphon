//go:build integration

package postgres_test

import (
	"path/filepath"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/postgres"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// pair makes a source and a destination that hold what the statements make.
func pair(t *testing.T, srcSQL, dstSQL string) (src, dst engine.Target) {
	t.Helper()
	src, dst = newDatabase(t, pgSrc, "src"), newDatabase(t, pgDst, "dst")
	execute(t, src, srcSQL)
	execute(t, dst, dstSQL)
	return src, dst
}

func execute(t *testing.T, on engine.Target, sql string) {
	t.Helper()
	_, err := connection(t, on).Exec(stacktest.Context(t), sql)
	require.NoError(t, err)
}

const partitioned = `
	CREATE TABLE ev (id int, y int) PARTITION BY RANGE (y);
	CREATE TABLE ev_1 PARTITION OF ev FOR VALUES FROM (0) TO (10);
	CREATE TABLE ev_2 PARTITION OF ev FOR VALUES FROM (10) TO (20);
	CREATE TABLE par (id int);
	CREATE TABLE kid () INHERITS (par);
	INSERT INTO ev SELECT g, g FROM generate_series(0, 19) g;
	INSERT INTO par VALUES (1);
	INSERT INTO kid VALUES (2), (3);`

// A table's partitions and children hold its rows: they come with it, and
// what is left out of it is never lost from the destination.
func TestTransfer_PartitionsOfAChosenTable(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	// The destination has other rows, and a partition of its own.
	const older = partitioned + `
		DELETE FROM ev; DELETE FROM par;
		CREATE TABLE ev_3 PARTITION OF ev FOR VALUES FROM (20) TO (30);
		INSERT INTO ev VALUES (100, 5), (101, 15), (102, 25);
		INSERT INTO kid VALUES (100);`
	counts := func(t *testing.T, on engine.Target) []int64 {
		t.Helper()
		return []int64{number(t, on, "SELECT count(*) FROM ev"), number(t, on, "SELECT count(*) FROM par"), number(t, on, "SELECT count(*) FROM ev WHERE id >= 100")}
	}
	for name, content := range map[string]engine.Content{"replaced": engine.ContentAll, "rows": engine.ContentDataReplace} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src, dst := pair(t, partitioned, older)
			req := siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Content: content}
			req.Selection = siphon.Objects{Tables: []string{"ev", "par"}}
			transfer(t, client, req)
			require.Equal(t, []int64{20, 3, 0}, counts(t, dst))
		})
	}
	t.Run("rows without a partition", func(t *testing.T) {
		t.Parallel()
		src, dst := pair(t, partitioned, older)
		transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst},
			Content: engine.ContentDataReplace, Selection: siphon.Objects{Exclude: []string{"ev_2", "kid"}}})
		require.EqualValues(t, 10, number(t, dst, "SELECT count(*) FROM ev_1"))
		require.EqualValues(t, 101, number(t, dst, "SELECT id FROM ev_2"))
		require.EqualValues(t, 101, number(t, dst, "SELECT sum(id) FROM par"))
	})
	t.Run("replaced without a partition", func(t *testing.T) {
		t.Parallel()
		src, dst := pair(t, partitioned, older)
		req := siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Selection: siphon.Objects{Exclude: []string{"ev_2"}}}
		_, err := client.PrepareTransfer(stacktest.Context(t), req)
		require.ErrorIs(t, err, siphon.ErrPartLeftOut)
		require.ErrorContains(t, err, "ev_2 is left out")
		// Where there is no such partition nothing is lost.
		req.To = siphon.ToDatabase{Target: newDatabase(t, pgDst, "empty")}
		transfer(t, client, req)
	})
	t.Run("without the table", func(t *testing.T) {
		t.Parallel()
		src, dst := pair(t, partitioned, older)
		transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Selection: siphon.Objects{Exclude: []string{"ev"}}})
		require.Equal(t, []int64{3, 3, 3}, counts(t, dst))
	})
	t.Run("rows without a partition detached at the source", func(t *testing.T) {
		t.Parallel()
		src, dst := pair(t, partitioned+"ALTER TABLE ev DETACH PARTITION ev_2;", older)
		_, err := client.PrepareTransfer(stacktest.Context(t), siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst},
			Content: engine.ContentDataReplace, Selection: siphon.Objects{Tables: []string{"ev"}}})
		require.ErrorIs(t, err, siphon.ErrPartLeftOut)
		require.ErrorContains(t, err, "ev_2 is left out")
	})
	t.Run("a forced restore without a partition", func(t *testing.T) {
		t.Parallel()
		src, dst := pair(t, partitioned, partitioned)
		dir := filepath.Join(t.TempDir(), "backup")
		backup, err := client.PrepareBackup(stacktest.Context(t), siphon.BackupRequest{From: src, Dir: dir, Selection: siphon.Objects{Exclude: []string{"ev_2"}}})
		require.NoError(t, err)
		defer func() { _ = backup.Close() }()
		_, err = backup.Run(stacktest.Context(t), nil)
		require.NoError(t, err)
		req := siphon.RestoreRequest{Dir: dir, To: dst, Force: true}
		_, err = client.PrepareRestore(stacktest.Context(t), req)
		require.ErrorIs(t, err, siphon.ErrPartLeftOut)
		require.ErrorContains(t, err, "ev_2")

		execute(t, dst, "ALTER TABLE ev DETACH PARTITION ev_2")
		restore, err := client.PrepareRestore(stacktest.Context(t), req)
		require.NoError(t, err)
		defer func() { _ = restore.Close() }()
		// It may be attached again before the restore runs.
		execute(t, dst, "ALTER TABLE ev ATTACH PARTITION ev_2 FOR VALUES FROM (10) TO (20)")
		_, err = restore.Run(stacktest.Context(t), nil)
		require.ErrorContains(t, err, "ev_2")
		require.EqualValues(t, 20, number(t, dst, "SELECT count(*) FROM ev"))
	})
	t.Run("a condition", func(t *testing.T) {
		t.Parallel()
		src, dst := pair(t, partitioned, "")
		transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst},
			Rows: siphon.Rows{Where: map[string]string{"ev": "id >= 8", "ev_2": "id < 12"}}})
		require.EqualValues(t, 4, number(t, dst, "SELECT count(*) FROM ev"))
	})
}

// A view that groups by a primary key depends on it, which pg_dump --clean
// works around in a way of its own.
func TestTransfer_AViewThatNeedsAKeyIsReplaced(t *testing.T) {
	t.Parallel()
	const schema = `
		CREATE TYPE size AS ENUM ('s', 'm');
		CREATE TABLE c (id int PRIMARY KEY, name text, size size);
		CREATE TABLE o (id int PRIMARY KEY, cid int REFERENCES c);
		CREATE VIEW "v ""1"" AS" AS SELECT c.id, c.name, c.size, count(o.id) AS "n;" FROM c LEFT JOIN o ON o.cid = c.id GROUP BY c.id;
		CREATE VIEW v2 AS SELECT * FROM "v ""1"" AS";
		CREATE MATERIALIZED VIEW mv AS SELECT * FROM v2;
		INSERT INTO c VALUES (1, 'a', 's'), (2, 'b', 'm');
		INSERT INTO o VALUES (1, 1);
		REFRESH MATERIALIZED VIEW mv;`
	client := newClient(t)
	check := func(t *testing.T, dst engine.Target) {
		t.Helper()
		require.EqualValues(t, 1, number(t, dst, `SELECT sum("n;") FROM v2`))
		require.EqualValues(t, 2, number(t, dst, `SELECT count(*) FROM mv`))
		require.EqualValues(t, 3, number(t, dst, "SELECT count(*) FROM pg_constraint WHERE contype IN ('p', 'f') AND connamespace = 'public'::regnamespace"))
	}
	for name, read := range map[string]engine.Read{"tables": engine.PerTable{}, "snapshot": engine.Snapshot{}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src, dst := pair(t, schema, "")
			for range 2 {
				transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Read: read})
				check(t, dst)
			}
		})
	}
	t.Run("restore", func(t *testing.T) {
		t.Parallel()
		// The view at the destination has other columns.
		src, dst := pair(t, schema, `CREATE TABLE c (id int PRIMARY KEY, other text); CREATE VIEW "v ""1"" AS" AS SELECT id, other FROM c GROUP BY id`)
		dir := filepath.Join(t.TempDir(), "backup")
		backup, err := client.PrepareBackup(stacktest.Context(t), siphon.BackupRequest{From: src, Dir: dir})
		require.NoError(t, err)
		defer func() { _ = backup.Close() }()
		_, err = backup.Run(stacktest.Context(t), nil)
		require.NoError(t, err)
		restore, err := client.PrepareRestore(stacktest.Context(t), siphon.RestoreRequest{Dir: dir, To: dst, Force: true})
		require.NoError(t, err)
		defer func() { _ = restore.Close() }()
		_, err = restore.Run(stacktest.Context(t), nil)
		require.NoError(t, err)
		check(t, dst)
	})
}

func TestTransfer_RowsOfExtensionsAreKept(t *testing.T) {
	t.Parallel()
	const schema = `
		CREATE EXTENSION citext;
		CREATE TABLE srs (id int PRIMARY KEY, mine bool);
		INSERT INTO srs SELECT g, false FROM generate_series(1, 100) g;
		ALTER EXTENSION citext ADD TABLE srs;
		SET allow_system_table_mods = on;
		UPDATE pg_extension SET extconfig = ARRAY['srs'::regclass::oid], extcondition = ARRAY['WHERE mine'] WHERE extname = 'citext';
		CREATE TABLE app (id int);
		INSERT INTO app VALUES (1);`
	for name, read := range map[string]engine.Read{"tables": engine.PerTable{}, "snapshot": engine.Snapshot{}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src, dst := pair(t, schema+"INSERT INTO srs VALUES (1000, true); INSERT INTO app VALUES (2)", schema)
			result := transfer(t, newClient(t), siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentDataReplace, Read: read})
			require.Contains(t, stacktest.Codes(result.Notices), postgres.NoticeExtensionRows)
			require.EqualValues(t, 100, number(t, dst, "SELECT count(*) FROM srs"))
			require.EqualValues(t, 2, number(t, dst, "SELECT count(*) FROM app"))
		})
	}
}

// A sequence that was there before never goes back, and one that comes with
// the move is not behind its rows.
func TestTransfer_Sequences(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	const schema = `
		CREATE SEQUENCE loose;
		CREATE SEQUENCE down INCREMENT -1 MINVALUE -10000 START -1;
		CREATE TABLE a (id bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, l bigint DEFAULT nextval('loose'), d bigint DEFAULT nextval('down'));`
	const three = "INSERT INTO a DEFAULT VALUES; INSERT INTO a DEFAULT VALUES; INSERT INTO a DEFAULT VALUES;"
	next := func(t *testing.T, on engine.Target) []int64 {
		t.Helper()
		return []int64{number(t, on, "SELECT nextval('a_id_seq')"), number(t, on, "SELECT nextval('loose')"), number(t, on, "SELECT nextval('down')")}
	}
	for name, read := range map[string]engine.Read{"tables": engine.PerTable{}, "snapshot": engine.Snapshot{}} {
		t.Run("ahead/"+name, func(t *testing.T) {
			t.Parallel()
			src, dst := pair(t, schema+three, schema+"SELECT setval('a_id_seq', 1000), setval('loose', 2000), setval('down', -3000); INSERT INTO a DEFAULT VALUES")
			transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentDataAppend, Read: read})
			require.Equal(t, []int64{1002, 2002, -3002}, next(t, dst))
		})
		t.Run("behind/"+name, func(t *testing.T) {
			t.Parallel()
			src, dst := pair(t, schema+three, schema)
			transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentDataReplace, Read: read})
			require.Equal(t, []int64{4, 4, -4}, next(t, dst))
		})
	}
	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		src, dst := pair(t, schema+three, "CREATE TABLE a (id bigint PRIMARY KEY, l bigint, d bigint)")
		transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Content: engine.ContentDataReplace})
	})
	t.Run("written while it moves", func(t *testing.T) {
		t.Parallel()
		src, dst := pair(t, "CREATE TABLE a (id bigserial PRIMARY KEY, v text); INSERT INTO a (v) SELECT 'x' FROM generate_series(1, 1000); ANALYZE", "")
		job, err := client.PrepareTransfer(stacktest.Context(t), siphon.TransferRequest{
			From: src, To: siphon.ToDatabase{Target: dst}, Read: engine.PerTable{ChunkRows: 500}, Jobs: 1})
		require.NoError(t, err)
		defer func() { _ = job.Close() }()
		result, err := job.Run(stacktest.Context(t), func(e engine.Event) {
			if e.Kind == engine.EventFinished && e.Phase == postgres.PhaseData && e.Chunk == 1 {
				execute(t, src, "INSERT INTO a (v) VALUES ('meanwhile')")
			}
		})
		stacktest.RequireDone(t, result, err)
		require.EqualValues(t, 1001, number(t, dst, "SELECT max(id) FROM a"))
		execute(t, dst, "INSERT INTO a (v) VALUES ('after')")
	})
}

// The sequence of a table that is left out stays out with it, unless a table
// that moves uses it.
func TestBackup_SequencesAreReadLast(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, pgSrc, "src")
	execute(t, src, "CREATE TABLE a (id bigserial PRIMARY KEY); INSERT INTO a DEFAULT VALUES; CREATE TABLE b (id bigserial PRIMARY KEY)")
	backup, err := newClient(t).PrepareBackup(stacktest.Context(t), siphon.BackupRequest{From: src, Dir: filepath.Join(t.TempDir(), "backup"), Jobs: 4})
	require.NoError(t, err)
	defer func() { _ = backup.Close() }()
	finished := 0
	_, err = backup.Run(stacktest.Context(t), func(e engine.Event) {
		if e.Kind == engine.EventStarted && e.Phase == postgres.PhaseSequences {
			require.Equal(t, e.Total-1, finished)
		}
		finished = e.Finished
	})
	require.NoError(t, err)
}

func TestTransfer_SequencesOfTablesLeftOut(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	const schema = `
		CREATE TABLE log (id serial PRIMARY KEY);
		CREATE TABLE numbered (id int GENERATED ALWAYS AS IDENTITY);
		CREATE TABLE x (id int);`
	t.Run("unused", func(t *testing.T) {
		t.Parallel()
		src, dst := pair(t, schema, schema+"SELECT setval('log_id_seq', 70)")
		transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Selection: siphon.Objects{Exclude: []string{"log", "numbered"}}})
		require.EqualValues(t, 71, number(t, dst, "SELECT nextval('log_id_seq')"))
	})
	t.Run("used", func(t *testing.T) {
		t.Parallel()
		src, dst := pair(t, schema+"CREATE TABLE y (id int DEFAULT nextval('log_id_seq')); INSERT INTO y DEFAULT VALUES", "")
		transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Selection: siphon.Objects{Exclude: []string{"log"}}})
		require.EqualValues(t, 2, number(t, dst, "SELECT nextval('log_id_seq')"))
	})
}

func TestTransfer_AConditionStaysOne(t *testing.T) {
	t.Parallel()
	src, dst := pair(t, "CREATE TABLE a (id int PRIMARY KEY, v text); INSERT INTO a VALUES (1, 'it''s ('), (2, 'x')", "")
	req := siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}}
	for _, where := range []string{"true)) TO PROGRAM 'cat >/dev/null' --", "true) OR (true", "true /*",
		"1=1)) TO STDOUT; COMMIT; DELETE FROM a; COPY (SELECT 1 WHERE (1=1", "v = $$'$$ )) TO PROGRAM 'cat' --'"} {
		req.Rows = siphon.Rows{Where: map[string]string{"a": where}}
		_, err := newClient(t).PrepareTransfer(stacktest.Context(t), req)
		require.ErrorIs(t, err, siphon.ErrInvalidRequest, where)
	}
	req.Rows = siphon.Rows{Where: map[string]string{"a": `("v" = 'it''s (' AND id IN (SELECT 1))`}}
	transfer(t, newClient(t), req)
	require.EqualValues(t, 1, number(t, dst, "SELECT count(*) FROM a"))
}

// The stack's user is a superuser, whom a read-only transaction does not keep
// from running programs on the server.
func TestSession_ReadOnlyQueryRunsNoProgram(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, pgSrc, "src")
	client := newClient(t)
	const program = "COPY (SELECT 1) TO PROGRAM 'cat >/dev/null'"
	for _, sql := range []string{
		"DO $$ BEGIN " + program + "; END $$", "/* /* */ SELECT 1 */ " + program, "-- x\r" + program + " --\nSELECT 1", "CALL p()", "SET x = 1", "",
	} {
		_, err := client.Query(stacktest.Context(t), siphon.QueryRequest{On: src, SQL: sql, ReadOnly: true})
		require.Error(t, err, sql)
		if sql != "" {
			require.ErrorIs(t, err, siphon.ErrReadOnly, sql)
		}
	}
	for _, sql := range []string{"SELECT 1", "(VALUES (1))", "TABLE pg_class", "SHOW TimeZone", "EXPLAIN SELECT 1", "WITH x AS (SELECT 1) SELECT * FROM x"} {
		_, err := client.Query(stacktest.Context(t), siphon.QueryRequest{On: src, SQL: sql, ReadOnly: true})
		require.NoError(t, err, sql)
	}
}

func TestSession_QueryRefusesCopy(t *testing.T) {
	t.Parallel()
	src := newDatabase(t, pgSrc, "src")
	for _, sql := range []string{"COPY pg_class TO STDOUT", "/* rows */ copy x FROM stdin"} {
		_, err := newClient(t).Query(stacktest.Context(t), siphon.QueryRequest{On: src, SQL: sql})
		require.ErrorIs(t, err, engine.ErrUnsupported)
	}
}

// A backup is data: psql runs none of its own commands in one that somebody
// else wrote, which could run any program.
func TestRestore_RunsNoProgram(t *testing.T) {
	t.Parallel()
	ran := filepath.Join(t.TempDir(), "ran")
	run := `\! touch ` + ran + "\n"
	for name, c := range map[string]struct{ sql, cleanup string }{
		"bare":                     {sql: run},
		"let out by its own key":   {sql: "\\restrict k\nCREATE TABLE a ();\n\\unrestrict k\n" + run + "\\unrestrict k\n"},
		"inside a statement":       {sql: "SELECT 1 " + run + ";\n"},
		"as the argument":          {sql: "\\unrestrict `touch " + ran + "`\n"},
		"after rows":               {sql: "CREATE TABLE a (b text);\nCOPY a FROM stdin;\nx\n\\.\n" + run},
		"output":                   {sql: "\\o |touch " + ran + "\nSELECT 1;\n"},
		"a program's rows":         {sql: "CREATE TABLE a (b text);\n\\copy a from program 'touch " + ran + "'\n"},
		"to clean up":              {sql: "SELECT 1/0;\n", cleanup: run},
		"to clean up, with a lock": {sql: "SELECT 1/0;\n", cleanup: "\\restrict k\n\\unrestrict k\n" + run},
	} {
		t.Run(name, func(t *testing.T) {
			dst := newDatabase(t, pgDst, "dst")
			j, err := newClient(t).PrepareRestore(stacktest.Context(t), siphon.RestoreRequest{Dir: stacktest.Forge(t, engine.PostgreSQL, c.sql, c.cleanup), To: dst})
			require.NoError(t, err)
			defer func() { _ = j.Close() }()
			_, err = j.Run(stacktest.Context(t), nil)
			require.ErrorIs(t, err, siphon.ErrRestoreFailed)
			require.NoFileExists(t, ran)
			require.Zero(t, number(t, dst, "SELECT count(*) FROM pg_class WHERE relname = 'a'"))
		})
	}
}

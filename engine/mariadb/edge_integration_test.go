//go:build integration

package mariadb_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// side is a database of the test's own, and root in it.
type side struct {
	engine.Target
	db *sql.DB
}

func newSide(t *testing.T, server stacktest.Maria, suffix string, statements ...string) side {
	t.Helper()
	name := server.Database(t, suffix)
	s := side{Target: server.Target(name), db: server.Open(t, "root", stacktest.MariaRoot, name)}
	stacktest.Exec(t, s.db, statements...)
	return s
}

// The server's read-only transaction is ended by a statement that is a
// program of its own.
func TestSession_ReadOnlyQueryCannotWrite(t *testing.T) {
	t.Parallel()
	on := newSide(t, src, "src", "CREATE TABLE a (id int PRIMARY KEY)", "INSERT INTO a VALUES (1)",
		"CREATE PROCEDURE p() BEGIN COMMIT; SET SESSION TRANSACTION READ WRITE; INSERT INTO a VALUES (2); COMMIT; END")
	client := newClient(t)
	for _, statement := range []string{
		"BEGIN NOT ATOMIC COMMIT; SET SESSION TRANSACTION READ WRITE; INSERT INTO a VALUES (2); COMMIT; END",
		"BEGIN NOT ATOMIC ROLLBACK; START TRANSACTION READ WRITE; INSERT INTO a VALUES (3); COMMIT; END",
		"IF 1 THEN COMMIT; SET SESSION TRANSACTION READ WRITE; INSERT INTO a VALUES (4); COMMIT; END IF",
		"/*!BEGIN NOT ATOMIC COMMIT; SET SESSION TRANSACTION READ WRITE; INSERT INTO a VALUES (5); COMMIT; END*/",
		"/*M! BEGIN NOT ATOMIC */ SELECT 1; /*! COMMIT; INSERT INTO a VALUES (6); END */",
		"CALL p()", "EXECUTE IMMEDIATE 'CALL p()'", "SET SESSION TRANSACTION READ WRITE",
		"SELECT 1 INTO /*! OUTFILE */ '/tmp/siphon'", "SELECT 1 INTO /*!50000OUTFILE '/tmp/siphon'*/", "SELECT 1 INTO /*M!100000DUMPFILE '/tmp/siphon'*/",
		"SELECT 1 INTO/**/OUTFILE '/tmp/siphon'",
	} {
		_, err := client.Query(stacktest.Context(t), siphon.QueryRequest{On: on.Target, SQL: statement, ReadOnly: true})
		require.ErrorIs(t, err, siphon.ErrReadOnly, statement)
		require.EqualValues(t, 1, queryInt(t, on.db, "SELECT count(*) FROM a"), statement)
	}
	for _, statement := range []string{
		"-- all\n(SELECT id FROM a) UNION SELECT 1", "WITH x AS (SELECT 1) SELECT * FROM x", "SHOW TABLES", "DESC a", "EXPLAIN SELECT 1", "VALUES (1)",
	} {
		_, err := client.Query(stacktest.Context(t), siphon.QueryRequest{On: on.Target, SQL: statement, ReadOnly: true})
		require.NoError(t, err, statement)
	}
}

func TestTransfer_SequencesAndCounters(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	// The table comes before the sequence by name.
	schema := []string{"CREATE SEQUENCE numbers", "CREATE TABLE a (id bigint PRIMARY KEY DEFAULT nextval(numbers), v int)",
		"CREATE TABLE counted (id int AUTO_INCREMENT PRIMARY KEY)"}
	filled := append(append([]string{}, schema...), "INSERT INTO a (v) VALUES (1), (2)", "DO SETVAL(numbers, 5000)",
		"INSERT INTO counted VALUES (1), (500)", "DELETE FROM counted WHERE id = 500")
	insert := []string{"INSERT INTO a (v) VALUES (3)", "INSERT INTO counted VALUES ()"}
	check := func(t *testing.T, on side) {
		t.Helper()
		stacktest.Exec(t, on.db, insert...)
		require.Greater(t, queryInt(t, on.db, "SELECT max(id) FROM a"), int64(5000))
		require.EqualValues(t, 501, queryInt(t, on.db, "SELECT max(id) FROM counted"))
	}
	t.Run("backup", func(t *testing.T) {
		t.Parallel()
		// Rows are written while it reads: the sequence is read after them.
		from, to := newSide(t, src, "src", filled...), newSide(t, dst, "dst")
		dir := filepath.Join(t.TempDir(), "backup")
		backup, err := client.PrepareBackup(stacktest.Context(t), siphon.BackupRequest{From: from.Target, Dir: dir, Jobs: 4})
		require.NoError(t, err)
		defer func() { _ = backup.Close() }()
		rows, sequence := false, false
		_, err = backup.Run(stacktest.Context(t), func(e engine.Event) {
			rows = rows || e.Kind == engine.EventFinished && e.Phase == mariadb.PhaseData && e.Covers.Table.Name == "a"
			if e.Kind == engine.EventStarted && e.Phase == mariadb.PhaseSequences {
				sequence = true
				require.True(t, rows, "the sequence is read before the rows are")
			}
		})
		require.NoError(t, err)
		require.True(t, sequence)
		restore, err := client.PrepareRestore(stacktest.Context(t), siphon.RestoreRequest{Dir: dir, To: to.Target})
		require.NoError(t, err)
		defer func() { _ = restore.Close() }()
		_, err = restore.Run(stacktest.Context(t), nil)
		require.NoError(t, err)
		check(t, to)
	})
	for name, read := range map[string]engine.Read{"tables": engine.PerTable{}, "snapshot": engine.Snapshot{}} {
		t.Run("all/"+name, func(t *testing.T) {
			t.Parallel()
			// On one server the copy could go on using the source's sequence.
			from, to, beside := newSide(t, src, "src", filled...), newSide(t, dst, "dst"), newSide(t, src, "beside")
			for _, to := range []side{to, beside} {
				transfer(t, client, siphon.TransferRequest{From: from.Target, To: siphon.ToDatabase{Target: to.Target}, Read: read})
				check(t, to)
			}
			require.EqualValues(t, 2, queryInt(t, from.db, "SELECT count(*) FROM a"))
			require.EqualValues(t, 1, queryInt(t, beside.db,
				"SELECT count(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND COLUMN_DEFAULT = CONCAT('nextval(`', DATABASE(), '`.`numbers`)')"))
		})
		t.Run("rows/"+name, func(t *testing.T) {
			t.Parallel()
			from, to := newSide(t, src, "src", filled...), newSide(t, dst, "dst", schema...)
			transfer(t, client, siphon.TransferRequest{From: from.Target, To: siphon.ToDatabase{Target: to.Target}, Read: read, Content: engine.ContentDataReplace})
			check(t, to)
			// One that is ahead stays there.
			stacktest.Exec(t, to.db, "DO SETVAL(numbers, 90000)")
			transfer(t, client, siphon.TransferRequest{From: from.Target, To: siphon.ToDatabase{Target: to.Target}, Read: read, Content: engine.ContentDataReplace})
			stacktest.Exec(t, to.db, insert...)
			require.Greater(t, queryInt(t, to.db, "SELECT max(id) FROM a"), int64(90000))
		})
	}
}

// A login that may empty a table and not set its counter fails with the rows
// still there.
func TestTransfer_ATableIsNotEmptiedInVain(t *testing.T) {
	t.Parallel()
	const table = "CREATE TABLE counted (id int AUTO_INCREMENT PRIMARY KEY)"
	from := newSide(t, src, "src", table, "INSERT INTO counted VALUES (1), (2)")
	to := newSide(t, dst, "dst", table, "INSERT INTO counted VALUES (7), (8), (9)")
	const user = "t_no_alter"
	root := dst.Root(t)
	stacktest.Exec(t, root, "CREATE OR REPLACE USER "+user+"@'%' IDENTIFIED BY 'made-up'",
		"GRANT SELECT, INSERT, DELETE, DROP ON "+stacktest.MariaIdent(to.Database)+".* TO "+user+"@'%'")
	t.Cleanup(func() { _, _ = root.Exec("DROP USER IF EXISTS " + user + "@'%'") })
	as := to.Target
	as.User, as.Credential = user, engine.Password{Value: "made-up"}
	for _, read := range []engine.Read{engine.PerTable{}, engine.Snapshot{}} {
		_, err := stacktest.Transfer(t, newClient(t), siphon.TransferRequest{
			From: from.Target, To: siphon.ToDatabase{Target: as}, Content: engine.ContentDataReplace, Read: read,
		})
		require.ErrorIs(t, err, siphon.ErrTransferFailed)
		require.ErrorContains(t, err, "ALTER command denied")
		require.EqualValues(t, 3, queryInt(t, to.db, "SELECT count(*) FROM counted"))
	}
}

func TestTransfer_WhatTheDumpToolLeavesOut(t *testing.T) {
	t.Parallel()
	schema := "CREATE TABLE h (id int PRIMARY KEY, f float) WITH SYSTEM VERSIONING"
	from := newSide(t, src, "src", schema, "INSERT INTO h VALUES (1, 1234567)", "UPDATE h SET f = 2")
	to := newSide(t, dst, "dst", schema, "INSERT INTO h VALUES (7, 7)")
	result := transfer(t, newClient(t), siphon.TransferRequest{From: from.Target, To: siphon.ToDatabase{Target: to.Target}, Content: engine.ContentDataReplace})
	require.Subset(t, stacktest.Codes(result.Notices), []string{mariadb.NoticeFloatRounded, mariadb.NoticeHistoryLeft})
	require.EqualValues(t, 1, queryInt(t, to.db, "SELECT sum(id) FROM h"))
}

// Rows that are appended go in whole or not at all.
func TestTransfer_AFailedAppendLeavesNothing(t *testing.T) {
	t.Parallel()
	const table = "CREATE TABLE a (id int PRIMARY KEY, v varchar(200))"
	from := newSide(t, src, "src", table, "INSERT INTO a SELECT seq, repeat('x', 150) FROM seq_1_to_100000", "ANALYZE TABLE a")
	to := newSide(t, dst, "dst", table, "INSERT INTO a VALUES (99999, 'mine')")
	_, err := stacktest.Transfer(t, newClient(t), siphon.TransferRequest{From: from.Target, To: siphon.ToDatabase{Target: to.Target},
		Read: engine.PerTable{ChunkRows: 50000}, Content: engine.ContentDataAppend})
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
	require.EqualValues(t, 1, queryInt(t, to.db, "SELECT count(*) FROM a"))
}

// A backup is data: the client runs no program in one that somebody else
// wrote, and sends the server none of this machine's files.
func TestRestore_RunsNoProgramAndReadsNoFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ran, file := filepath.Join(dir, "ran"), filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, []byte("private\n"), 0o600))
	for name, c := range map[string]struct{ sql, cleanup string }{
		"a program":    {sql: "\\! touch " + ran + "\n;\n"},
		"system":       {sql: "system touch " + ran + "\n;\n"},
		"a file":       {sql: "LOAD DATA LOCAL INFILE '" + file + "' INTO TABLE a;\n"},
		"source":       {sql: "source " + file + "\n;\n"},
		"to clean up":  {sql: "SELECT nothing;\n", cleanup: "\\! touch " + ran + "\n"},
		"its own file": {sql: "SELECT nothing;\n", cleanup: "LOAD DATA LOCAL INFILE '" + file + "' INTO TABLE a;\n"},
	} {
		t.Run(name, func(t *testing.T) {
			to := newSide(t, dst, "dst", "CREATE TABLE a (b text)")
			j, err := newClient(t).PrepareRestore(stacktest.Context(t), siphon.RestoreRequest{Dir: stacktest.Forge(t, engine.MariaDB, c.sql, c.cleanup), To: to.Target, Force: true})
			require.NoError(t, err)
			defer func() { _ = j.Close() }()
			_, err = j.Run(stacktest.Context(t), nil)
			require.ErrorIs(t, err, siphon.ErrRestoreFailed)
			require.NoFileExists(t, ran)
			require.Zero(t, queryInt(t, to.db, "SELECT count(*) FROM a"))
		})
	}
}

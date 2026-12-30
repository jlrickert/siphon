//go:build integration

package mariadb_test

import (
	"database/sql"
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
		"SELECT 1 INTO /*! OUTFILE */ '/tmp/siphon'",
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

//go:build integration

package mariadb_test

import (
	"context"
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

func TestSession_Execute(t *testing.T) {
	t.Parallel()
	s := session(t, dst.Target(dst.Database(t, "db")))
	ctx := stacktest.Context(t)
	run := func(statements ...string) ([]engine.QueryResult, error) {
		return s.(engine.Executor).Execute(ctx, statements, engine.ExecuteOptions{MaxRows: 2})
	}
	count := func() string {
		got, err := s.Query(ctx, "SELECT COUNT(*) FROM t", engine.QueryOptions{})
		require.NoError(t, err)
		return got.Rows[0][0]
	}
	_, err := run("CREATE TABLE t (id INT PRIMARY KEY, n INT)")
	require.NoError(t, err)

	got, err := run("INSERT INTO t VALUES (1, 1), (2, 2), (3, 3)", "UPDATE t SET n = 9 WHERE id < 3", "SELECT id, n FROM t ORDER BY id",
		"DELETE FROM t WHERE id = 1 RETURNING id")
	require.NoError(t, err)
	require.EqualValues(t, 3, got[0].Affected)
	require.EqualValues(t, 2, got[1].Affected)
	require.Equal(t, [][]string{{"1", "9"}, {"2", "9"}}, got[2].Rows)
	require.True(t, got[2].Truncated)
	require.Zero(t, got[2].Affected)
	require.Equal(t, [][]string{{"1"}}, got[3].Rows)
	require.Equal(t, "2", count())

	// All or nothing, and what a table's change committed is told.
	var failed *engine.StatementError
	_, err = run("DELETE FROM t", "INSERT INTO nowhere VALUES (1)")
	require.ErrorAs(t, err, &failed)
	require.Equal(t, 2, failed.Statement)
	require.False(t, failed.Kept)
	require.Equal(t, "2", count())
	_, err = run("DELETE FROM t WHERE id = 2", "ALTER TABLE t ADD COLUMN x INT", "DELETE FROM t", "SELECT nothing")
	require.ErrorAs(t, err, &failed)
	require.Equal(t, 4, failed.Statement)
	require.True(t, failed.Kept)
	require.Equal(t, "1", count(), "the change after the table's is undone")

	// The session goes on as it was.
	auto, err := s.Query(ctx, "SELECT @@autocommit", engine.QueryOptions{})
	require.NoError(t, err)
	require.Equal(t, "1", auto.Rows[0][0])
}

// The server stops what takes too long, whoever waits, and what nobody waits
// for any more.
func TestSession_TimeLimit(t *testing.T) {
	t.Parallel()
	s := session(t, dst.Target(dst.Database(t, "db")))
	ctx := stacktest.Context(t)
	running := func() string {
		got, err := s.Query(ctx, "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE DB = DATABASE() AND INFO LIKE '%2000000047%' AND ID <> CONNECTION_ID()", engine.QueryOptions{})
		require.NoError(t, err)
		return got.Rows[0][0]
	}
	start := time.Now()
	for _, readOnly := range []bool{true, false} {
		_, err := s.Query(ctx, "SELECT COUNT(*) FROM seq_1_to_2000000047 WHERE MD5(seq) = 'x'", engine.QueryOptions{ReadOnly: readOnly, Timeout: 300 * time.Millisecond})
		require.Error(t, err)
	}
	_, err := s.(engine.Executor).Execute(ctx, []string{"SELECT COUNT(*) FROM seq_1_to_2000000047 WHERE MD5(seq) = 'x'"}, engine.ExecuteOptions{Timeout: 300 * time.Millisecond})
	require.Error(t, err)
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	_, err = s.(engine.Executor).Execute(short, []string{"SELECT COUNT(*) FROM seq_1_to_2000000047 WHERE MD5(seq) = 'x'"}, engine.ExecuteOptions{})
	require.Error(t, err)
	require.Less(t, time.Since(start), 20*time.Second)
	require.Eventually(t, func() bool { return running() == "0" }, 5*time.Second, 100*time.Millisecond)
	// The limit does not stay.
	got, err := s.Query(ctx, "SELECT @@max_statement_time = @@global.max_statement_time", engine.QueryOptions{})
	require.NoError(t, err)
	require.Equal(t, "1", got.Rows[0][0])
}

func TestSession_MaxBytes(t *testing.T) {
	t.Parallel()
	s := session(t, dst.Target(dst.Database(t, "db")))
	ctx := stacktest.Context(t)
	for _, readOnly := range []bool{true, false} {
		got, err := s.Query(ctx, "SELECT REPEAT('x', 1000) FROM seq_1_to_5", engine.QueryOptions{ReadOnly: readOnly, MaxBytes: 2500})
		require.NoError(t, err)
		require.Len(t, got.Rows, 2)
		require.True(t, got.Truncated)
	}
	got, err := s.Query(ctx, "SELECT REPEAT('x', 1000) FROM seq_1_to_5", engine.QueryOptions{MaxBytes: 5000})
	require.NoError(t, err)
	require.Len(t, got.Rows, 5)
	require.False(t, got.Truncated)
}

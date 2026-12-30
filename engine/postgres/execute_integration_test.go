//go:build integration

package postgres_test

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
	s, err := open(t, newDatabase(t, pgDst, "db"))
	require.NoError(t, err)
	ctx := stacktest.Context(t)
	run := func(statements ...string) ([]engine.QueryResult, error) {
		return s.(engine.Executor).Execute(ctx, statements, engine.ExecuteOptions{MaxRows: 2, Timeout: time.Minute})
	}
	count := func() string {
		got, err := s.Query(ctx, "SELECT COUNT(*) FROM t", engine.QueryOptions{})
		require.NoError(t, err)
		return got.Rows[0][0]
	}
	_, err = run("CREATE TABLE t (id int PRIMARY KEY, n int)")
	require.NoError(t, err)

	got, err := run("INSERT INTO t VALUES (1, 1), (2, 2), (3, 3)", "WITH u AS (SELECT 9 AS n) UPDATE t SET n = u.n FROM u WHERE id < 3",
		"SELECT id, n FROM t ORDER BY id", "DELETE FROM t WHERE id = 1 RETURNING id")
	require.NoError(t, err)
	require.EqualValues(t, 3, got[0].Affected)
	require.EqualValues(t, 2, got[1].Affected)
	require.Equal(t, [][]string{{"1", "9"}, {"2", "9"}}, got[2].Rows)
	require.True(t, got[2].Truncated)
	require.Zero(t, got[2].Affected)
	require.Equal(t, [][]string{{"1"}}, got[3].Rows)
	require.EqualValues(t, 1, got[3].Affected)
	require.Equal(t, "2", count())

	// All or nothing, changes of tables too.
	var failed *engine.StatementError
	_, err = run("DELETE FROM t", "ALTER TABLE t ADD COLUMN x int", "SELECT nothing")
	require.ErrorAs(t, err, &failed)
	require.Equal(t, 3, failed.Statement)
	require.False(t, failed.Kept)
	require.Equal(t, "2", count())
	_, err = run("SELECT x FROM t")
	require.Error(t, err)

	// What is put off to the end fails there.
	_, err = run("CREATE TABLE child (id int REFERENCES t DEFERRABLE INITIALLY DEFERRED)")
	require.NoError(t, err)
	_, err = run("INSERT INTO child VALUES (99)", "SELECT 1")
	require.ErrorAs(t, err, &failed)
	require.Equal(t, 3, failed.Statement)

	// A statement that ends the transaction is told of, and one that runs in
	// none does by itself.
	_, err = run("DELETE FROM t WHERE id = 2", "COMMIT", "SELECT 1")
	require.ErrorAs(t, err, &failed)
	require.Equal(t, 2, failed.Statement)
	require.True(t, failed.Kept)
	_, err = run("VACUUM t")
	require.NoError(t, err)
	_, err = run("SELECT 1", "COPY t TO STDOUT")
	require.ErrorIs(t, err, engine.ErrUnsupported)

	limit, err := s.Query(ctx, "SHOW statement_timeout", engine.QueryOptions{})
	require.NoError(t, err)
	require.Equal(t, "0", limit.Rows[0][0], "the limit does not stay")
}

// The server stops what takes too long, and what nobody waits for any more.
func TestSession_TimeLimit(t *testing.T) {
	t.Parallel()
	target := newDatabase(t, pgDst, "db")
	s, err := open(t, target)
	require.NoError(t, err)
	ctx := stacktest.Context(t)
	start := time.Now()
	for _, readOnly := range []bool{true, false} {
		_, err := s.Query(ctx, "SELECT pg_sleep(47)", engine.QueryOptions{ReadOnly: readOnly, Timeout: 300 * time.Millisecond})
		require.ErrorContains(t, err, "statement timeout")
	}
	_, err = s.(engine.Executor).Execute(ctx, []string{"SELECT 1", "SELECT pg_sleep(47)"}, engine.ExecuteOptions{Timeout: 300 * time.Millisecond})
	require.ErrorContains(t, err, "statement timeout")

	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	_, err = s.(engine.Executor).Execute(short, []string{"SELECT pg_sleep(47)"}, engine.ExecuteOptions{})
	require.Error(t, err)
	require.Less(t, time.Since(start), 20*time.Second)
	look := connection(t, target)
	require.Eventually(t, func() bool {
		var n int
		require.NoError(t, look.QueryRow(ctx, "SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND state = 'active' AND pid <> pg_backend_pid()").Scan(&n))
		return n == 0
	}, 10*time.Second, 100*time.Millisecond)
}

func TestSession_MaxBytes(t *testing.T) {
	t.Parallel()
	s, err := open(t, newDatabase(t, pgDst, "db"))
	require.NoError(t, err)
	ctx := stacktest.Context(t)
	for _, readOnly := range []bool{true, false} {
		got, err := s.Query(ctx, "SELECT repeat('x', 1000) FROM generate_series(1, 5)", engine.QueryOptions{ReadOnly: readOnly, MaxBytes: 2500})
		require.NoError(t, err)
		require.Len(t, got.Rows, 2)
		require.True(t, got.Truncated)
	}
	got, err := s.Query(ctx, "SELECT repeat('x', 1000) FROM generate_series(1, 5)", engine.QueryOptions{MaxBytes: 5000})
	require.NoError(t, err)
	require.Len(t, got.Rows, 5)
	require.False(t, got.Truncated)
}

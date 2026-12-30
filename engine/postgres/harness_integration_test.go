//go:build integration

package postgres_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/postgres"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// These tests run in the stack's tools container, from pg-src (the newest
// release) to pg-dst (an older one), in databases of their own:
//
//	stack/stack.sh run go test -race -tags integration -count=1 ./engine/postgres/...
var pgSrc, pgDst = stacktest.PostgresSource, stacktest.PostgresDestination

func newClient(t *testing.T) *siphon.Client {
	t.Helper()
	return stacktest.Client(t, postgres.New())
}

// newDatabase makes a database of the test's own on srv that holds fixtures.
func newDatabase(t *testing.T, srv stacktest.Postgres, suffix string, fixtures ...string) engine.Target {
	t.Helper()
	return srv.Target(srv.Database(t, suffix, fixtures...))
}

// connection connects straight to a target's database, past siphon.
func connection(t *testing.T, target engine.Target) *pgx.Conn {
	t.Helper()
	return stacktest.Postgres{Host: target.Address.Host}.Conn(t, target.Database)
}

// open opens the engine's session on a target through the direct connector.
func open(t *testing.T, target engine.Target) (engine.Session, error) {
	t.Helper()
	target.Address.Port = postgres.DefaultPort
	link, err := connect.Direct(stacktest.Runtime(t)).Connect(stacktest.Context(t), target, engine.Need{Database: target.Database})
	require.NoError(t, err)
	t.Cleanup(func() { _ = link.Close() })
	session, err := postgres.New().Open(stacktest.Context(t), link, target.Database)
	if err == nil {
		t.Cleanup(func() { _ = session.Close() })
	}
	return session, err
}

// transfer prepares and runs req and requires every step done.
func transfer(t *testing.T, client *siphon.Client, req siphon.TransferRequest) *siphon.TransferResult {
	t.Helper()
	result, err := stacktest.Transfer(t, client, req)
	stacktest.RequireDone(t, result, err)
	return result
}

// rows reads a table straight from the server, every value as text, in
// the order of its first column.
func rows(t *testing.T, conn *pgx.Conn, table string) [][]string {
	t.Helper()
	reader := conn.PgConn().ExecParams(stacktest.Context(t),
		"SELECT * FROM "+table+" ORDER BY 1", nil, nil, nil, nil)
	var out [][]string
	for reader.NextRow() {
		values := reader.Values()
		row := make([]string, len(values))
		for i, v := range values {
			if v == nil {
				row[i] = "<null>"
			} else {
				row[i] = string(v)
			}
		}
		out = append(out, row)
	}
	_, err := reader.Close()
	require.NoError(t, err, table)
	return out
}

// requireSame requires the tables to hold the same rows on both sides.
func requireSame(t *testing.T, a, b engine.Target, tables ...string) {
	t.Helper()
	ca, cb := connection(t, a), connection(t, b)
	for _, table := range tables {
		require.Equal(t, rows(t, ca, table), rows(t, cb, table), table)
	}
}

// number runs a query of one number straight on a database.
func number(t *testing.T, target engine.Target, sql string) int64 {
	t.Helper()
	var n int64
	err := connection(t, target).QueryRow(stacktest.Context(t), sql).Scan(&n)
	require.NoError(t, err, sql)
	return n
}

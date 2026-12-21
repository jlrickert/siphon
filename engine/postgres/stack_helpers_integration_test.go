//go:build integration

package postgres_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/postgres"
	"github.com/jlrickert/siphon/transport"
	"github.com/stretchr/testify/require"
)

// The stack's PostgreSQL servers: pg-src runs the newest release and
// pg-dst an older one; remote-pg is reached only through the SSH host.
// Every test makes databases of its own, under names that start with the
// test's, and drops them when it ends; none writes into shop.
const (
	srcHost       = "pg-src"
	dstHost       = "pg-dst"
	stackUser     = "siphon"
	stackPassword = "siphonpass"
)

// server is a target for a stack server's database (the server itself
// when database is empty), logged in to with the stack's password.
func server(host, database string) engine.Target {
	return engine.Target{
		Name: host, Kind: engine.PostgreSQL, Address: engine.Address{Host: host, Port: 5432},
		User: stackUser, Database: database, Credential: engine.Password{Value: stackPassword},
	}
}

// fixturesDir is fixtures/postgresql in the repository.
func fixturesDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(file), "..", "..", "fixtures", "postgresql")
}

func testContext(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// adminConn connects straight to a stack server, past siphon, to set up and
// look at what a test needs.
func adminConn(t *testing.T, host, database string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig("host=" + host + " port=5432 user=" + stackUser + " password=" + stackPassword +
		" dbname=" + database + " sslmode=disable")
	require.NoError(t, err)
	conn, err := pgx.ConnectConfig(testContext(t, time.Minute), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// newDatabase makes a database on host named name, loaded with the
// fixtures named (fixtures/postgresql/NAME.sql) and analysed, and drops it
// when t ends.
func newDatabase(t *testing.T, host, name string, fixtures ...string) engine.Target {
	t.Helper()
	ctx := testContext(t, 5*time.Minute)
	dropDatabase(t, host, name)
	admin := adminConn(t, host, "postgres")
	_, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize())
	require.NoError(t, err)
	t.Cleanup(func() { dropDatabase(t, host, name) })
	if len(fixtures) > 0 {
		db := adminConn(t, host, name)
		for _, fixture := range fixtures {
			sql, err := os.ReadFile(filepath.Join(fixturesDir(t), fixture+".sql"))
			require.NoError(t, err)
			_, err = db.PgConn().Exec(ctx, string(sql)).ReadAll()
			require.NoError(t, err, fixture)
		}
		// The row counts the planner splits tables by.
		_, err = db.Exec(ctx, "ANALYZE")
		require.NoError(t, err)
	}
	return server(host, name)
}

// dropDatabase drops a database of host if it is there.
func dropDatabase(t *testing.T, host, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cfg, err := pgx.ParseConfig("host=" + host + " port=5432 user=" + stackUser + " password=" + stackPassword +
		" dbname=postgres sslmode=disable")
	require.NoError(t, err)
	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	require.NoError(t, err)
}

// newRuntime is a runtime on the machine's files, with an environment of
// its own: the PATH and a home with nothing in it.
func newRuntime(t *testing.T) *toolkit.Runtime {
	t.Helper()
	rt, err := toolkit.NewTestRuntime("", t.TempDir(), "root")
	require.NoError(t, err)
	require.NoError(t, rt.Set("PATH", os.Getenv("PATH")))
	return rt
}

// newClient is a library client with the PostgreSQL engine, the direct
// connector and SSH through transport.
func newClient(t *testing.T) *siphon.Client {
	t.Helper()
	rt := newRuntime(t)
	return newClientWith(t, rt, connect.Direct(rt, transport.New(rt, transport.Options{})))
}

func newClientWith(t *testing.T, rt *toolkit.Runtime, connector engine.Connector) *siphon.Client {
	t.Helper()
	client, err := siphon.New(siphon.Options{Runtime: rt, Engines: []engine.Engine{postgres.New()}, Connector: connector})
	require.NoError(t, err)
	return client
}

// transfer prepares and runs req and requires every step done.
func transfer(t *testing.T, client *siphon.Client, req siphon.TransferRequest) *siphon.TransferResult {
	t.Helper()
	ctx := testContext(t, 5*time.Minute)
	job, err := client.PrepareTransfer(ctx, req)
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	result, err := job.Run(ctx, nil)
	require.NoError(t, err)
	for _, step := range result.Steps {
		require.Equal(t, engine.StatusDone, step.Status, "%s %s: %v", step.Phase, step.Covers.Table, step.Err)
	}
	return result
}

// rows reads a table straight from the server, every value as text, in
// the order of its first column.
func rows(t *testing.T, conn *pgx.Conn, table string) [][]string {
	t.Helper()
	reader := conn.PgConn().ExecParams(testContext(t, time.Minute),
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
	ca, cb := adminConn(t, a.Address.Host, a.Database), adminConn(t, b.Address.Host, b.Database)
	for _, table := range tables {
		require.Equal(t, rows(t, ca, table), rows(t, cb, table), table)
	}
}

// number runs a query of one number straight on a database.
func number(t *testing.T, target engine.Target, sql string) int64 {
	t.Helper()
	var n int64
	err := adminConn(t, target.Address.Host, target.Database).QueryRow(testContext(t, time.Minute), sql).Scan(&n)
	require.NoError(t, err, sql)
	return n
}

func codes(notices []engine.Notice) []string {
	var out []string
	for _, n := range notices {
		out = append(out, n.Code)
	}
	return out
}

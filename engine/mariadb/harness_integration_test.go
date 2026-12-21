//go:build integration

package mariadb_test

import (
	"context"
	"database/sql"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/jlrickert/siphon/transport"
	"github.com/stretchr/testify/require"
)

// These tests run in the stack's tools container, against maria-src (the
// newest release) and maria-dst (an older one), and maria behind the SSH
// host remote. Every test makes databases of its own, named after it
// (conformance.Name), as root, and grants them to the stack's user siphon,
// who does the moving. They never write into the seeded shop.
const (
	stackUser     = "siphon"
	stackPassword = "siphonpass"
	rootPassword  = "rootpass"

	source      = "maria-src"
	destination = "maria-dst"
)

// fixture is the path of a fixture of fixtures/mariadb.
func fixture(name string) string {
	return filepath.Join("..", "..", "fixtures", "mariadb", name+".sql")
}

// testContext is bounded, so a hung tool fails the test.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// server is a MariaDB server of the stack, and how to reach it. A server
// behind the SSH host is dialed through a hop.
type server struct {
	host string
	dial func(ctx context.Context) (net.Conn, error)
}

var (
	srcServer = server{host: source}
	dstServer = server{host: destination}
)

// open opens the Go driver on srv as user, in database.
func (srv server) open(t *testing.T, user, password, database string) *sql.DB {
	t.Helper()
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.DBName = user, password, database
	cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(srv.host, "3306")
	if srv.dial != nil {
		dial := srv.dial
		cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }
	}
	connector, err := mysql.NewConnector(cfg)
	require.NoError(t, err)
	db := sql.OpenDB(connector)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// root is the server's root, in no database.
func (srv server) root(t *testing.T) *sql.DB { return srv.open(t, "root", rootPassword, "") }

func execSQL(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		_, err := db.ExecContext(testContext(t), statement)
		require.NoError(t, err, statement)
	}
}

// grant gives siphon the database name, which need not exist yet, and
// drops it and takes the grant back when t ends.
func (srv server) grant(t *testing.T, name string) {
	t.Helper()
	root := srv.root(t)
	execSQL(t, root, "GRANT ALL ON "+ident(name)+".* TO 'siphon'@'%'")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = root.ExecContext(ctx, "DROP DATABASE IF EXISTS "+ident(name))
		_, _ = root.ExecContext(ctx, "REVOKE ALL PRIVILEGES ON "+ident(name)+".* FROM 'siphon'@'%'")
	})
}

// database makes a database of t's own on srv, named with suffix, and
// loads the fixtures into it as root. Its tables' statistics are brought
// up to date, so what the server estimates of them is what they hold.
func (srv server) database(t *testing.T, suffix string, fixtures ...string) string {
	t.Helper()
	name := conformance.Name(t, suffix)
	srv.grant(t, name)
	execSQL(t, srv.root(t), "DROP DATABASE IF EXISTS "+ident(name), "CREATE DATABASE "+ident(name))
	if len(fixtures) == 0 {
		return name
	}
	require.Nil(t, srv.dial, "fixtures go in through the client, directly")
	options := filepath.Join(t.TempDir(), "root.cnf")
	require.NoError(t, os.WriteFile(options, []byte("[client]\npassword="+rootPassword+"\nloose-ssl-verify-server-cert=OFF\n"), 0o600))
	for _, f := range fixtures {
		in, err := os.Open(fixture(f))
		require.NoError(t, err)
		cmd := exec.CommandContext(testContext(t), "mariadb", "--defaults-file="+options, "--host="+srv.host, "--user=root",
			"--comments", "--default-character-set=utf8mb4", name)
		cmd.Stdin = in
		out, err := cmd.CombinedOutput()
		_ = in.Close()
		require.NoError(t, err, "loading %s: %s", f, out)
	}
	analyze(t, srv.open(t, "root", rootPassword, name))
	return name
}

// analyze brings the statistics of every table of db's database up to
// date.
func analyze(t *testing.T, db *sql.DB) {
	t.Helper()
	tables := column(t, db, "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE'")
	for _, table := range tables {
		rows, err := db.QueryContext(testContext(t), "ANALYZE TABLE "+ident(table))
		require.NoError(t, err)
		_ = rows.Close()
	}
}

func ident(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

// column returns the first column of a query's rows, as text.
func column(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(testContext(t), query, args...)
	require.NoError(t, err, query)
	defer func() { _ = rows.Close() }()
	var values []string
	for rows.Next() {
		var value sql.NullString
		require.NoError(t, rows.Scan(&value))
		values = append(values, value.String)
	}
	require.NoError(t, rows.Err())
	return values
}

func queryInt(t *testing.T, db *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var n sql.NullInt64
	require.NoError(t, db.QueryRowContext(testContext(t), query, args...).Scan(&n), query)
	return n.Int64
}

// target is database on srv as the stack's user, with the password from
// configuration. Its port is left for the library to fill in.
func target(host, database string) engine.Target {
	return engine.Target{
		Name: host, Kind: engine.MariaDB, Address: engine.Address{Host: host},
		User: stackUser, Database: database, Credential: engine.Password{Value: stackPassword},
	}
}

// newRuntime is a runtime on the machine's files, with the PATH and a home
// of its own, so nothing but what a test names is used to log in.
func newRuntime(t *testing.T) *toolkit.Runtime {
	t.Helper()
	rt, err := toolkit.NewTestRuntime("", t.TempDir(), "root")
	require.NoError(t, err)
	require.NoError(t, rt.Set("PATH", os.Getenv("PATH")))
	return rt
}

// newClient is a client with the MariaDB engine and the direct connector,
// which reaches the SSH host through transport.
func newClient(t *testing.T) *siphon.Client {
	t.Helper()
	rt := newRuntime(t)
	root, err := os.MkdirTemp("/tmp", "maria-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	client, err := siphon.New(siphon.Options{
		Runtime: rt, Engines: []engine.Engine{mariadb.New()},
		Connector: connect.Direct(rt, transport.New(rt, transport.Options{TempDir: root})),
	})
	require.NoError(t, err)
	return client
}

// transfer prepares and runs req, and returns the job's notices with the
// result.
func transfer(t *testing.T, client *siphon.Client, req siphon.TransferRequest) (*siphon.TransferResult, error) {
	t.Helper()
	job, err := client.PrepareTransfer(testContext(t), req)
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	return job.Run(testContext(t), nil)
}

// requireDone requires every step of result done.
func requireDone(t *testing.T, result *siphon.TransferResult, err error) {
	t.Helper()
	require.NoError(t, err)
	require.NotEmpty(t, result.Steps)
	for _, step := range result.Steps {
		require.Equal(t, engine.StatusDone, step.Status, "%s %s: %v", step.Phase, step.Covers.Table, step.Err)
	}
}

func hasNotice(notices []engine.Notice, code string) bool {
	for _, n := range notices {
		if n.Code == code {
			return true
		}
	}
	return false
}

// rows returns every row of a table, as the library reads them.
func rows(t *testing.T, client *siphon.Client, on engine.Target, table string) [][]string {
	t.Helper()
	result, err := client.Query(testContext(t), siphon.QueryRequest{On: on, SQL: "SELECT * FROM " + ident(table) + " ORDER BY 1"})
	require.NoError(t, err, table)
	return result.Rows
}

// checksums are the server's checksums of tables in database.
func checksums(t *testing.T, db *sql.DB, database string, tables ...string) map[string]int64 {
	t.Helper()
	sums := map[string]int64{}
	for _, table := range tables {
		var name string
		var sum sql.NullInt64
		require.NoError(t, db.QueryRowContext(testContext(t), "CHECKSUM TABLE "+ident(database)+"."+ident(table)).Scan(&name, &sum))
		require.True(t, sum.Valid, "table %s is missing", table)
		sums[table] = sum.Int64
	}
	return sums
}

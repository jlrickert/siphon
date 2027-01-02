//go:build integration

package stacktest

import (
	"context"
	"database/sql"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/stretchr/testify/require"
)

// MariaRoot is the password of root on the MariaDB servers.
const MariaRoot = "rootpass"

// Maria is a MariaDB server of the stack.
type Maria struct {
	Host string
	// Dial reaches a server that is not on the stack's network, such as one
	// behind the SSH host. Nil dials Host.
	Dial func(ctx context.Context) (net.Conn, error)
}

// MariaSource runs the newest release and MariaDestination an older one.
// MariaOld is a source of a release out of support, and MariaLogging a
// destination that writes a binary log.
var (
	MariaSource      = Maria{Host: "maria-src"}
	MariaDestination = Maria{Host: "maria-dst"}
	MariaOld         = Maria{Host: "maria-old"}
	MariaLogging     = Maria{Host: "maria-log"}
)

// Target is a database of the server, as the stack's user.
func (m Maria) Target(database string) engine.Target { return Target(engine.MariaDB, m.Host, database) }

// Open opens a database of the server with the Go driver, apart from
// siphon.
func (m Maria) Open(t *testing.T, user, password, database string) *sql.DB {
	t.Helper()
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.DBName = user, password, database
	cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(m.Host, "3306")
	if m.Dial != nil {
		cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return m.Dial(ctx) }
	}
	connector, err := mysql.NewConnector(cfg)
	require.NoError(t, err)
	db := sql.OpenDB(connector)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// Root is the server's root, in no database.
func (m Maria) Root(t *testing.T) *sql.DB {
	t.Helper()
	return m.Open(t, "root", MariaRoot, "")
}

// Exec runs statements.
func Exec(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		_, err := db.ExecContext(Context(t), statement)
		require.NoError(t, err, statement)
	}
}

// Reserve returns the name of a database of the test's own that is not
// there. The stack's user may make it. It is dropped when the test ends.
func (m Maria) Reserve(t *testing.T, suffix string) string {
	t.Helper()
	name := conformance.Name(t, suffix)
	root := m.Root(t)
	Exec(t, root, "DROP DATABASE IF EXISTS "+MariaIdent(name), "GRANT ALL ON "+MariaIdent(name)+".* TO 'siphon'@'%'")
	t.Cleanup(func() {
		ctx, cancel := cleanupContext()
		defer cancel()
		_, _ = root.ExecContext(ctx, "DROP DATABASE IF EXISTS "+MariaIdent(name))
		_, _ = root.ExecContext(ctx, "REVOKE ALL PRIVILEGES ON "+MariaIdent(name)+".* FROM 'siphon'@'%'")
	})
	return name
}

// Database makes a database of the test's own that holds fixtures, loaded
// by root with the mariadb client, and returns its name. Its statistics are
// brought up to date, as tables are split by them.
func (m Maria) Database(t *testing.T, suffix string, fixtures ...string) string {
	t.Helper()
	name := m.Reserve(t, suffix)
	Exec(t, m.Root(t), "CREATE DATABASE "+MariaIdent(name))
	if len(fixtures) == 0 {
		return name
	}
	require.Nil(t, m.Dial, "fixtures go in through the client, directly")
	options := filepath.Join(t.TempDir(), "root.cnf")
	require.NoError(t, os.WriteFile(options, []byte("[client]\npassword="+MariaRoot+"\nloose-ssl-verify-server-cert=OFF\n"), 0o600))
	for _, fixture := range fixtures {
		in, err := os.Open(Fixture(t, "mariadb", fixture))
		require.NoError(t, err)
		load := exec.CommandContext(Context(t), "mariadb", "--defaults-file="+options, "--host="+m.Host, "--user=root",
			"--comments", "--default-character-set=utf8mb4", name)
		load.Stdin = in
		out, err := load.CombinedOutput()
		_ = in.Close()
		require.NoError(t, err, "loading %s: %s", fixture, out)
	}
	db := m.Open(t, "root", MariaRoot, name)
	for _, table := range MariaColumn(t, db, "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE'") {
		MariaColumn(t, db, "ANALYZE TABLE "+MariaIdent(table))
	}
	return name
}

// MariaColumn returns the first column of a query's rows, as text.
func MariaColumn(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(Context(t), query, args...)
	require.NoError(t, err, query)
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	require.NoError(t, err)
	var values []string
	for rows.Next() {
		var value sql.NullString
		targets := []any{&value}
		for range columns[1:] {
			targets = append(targets, new(sql.RawBytes))
		}
		require.NoError(t, rows.Scan(targets...))
		values = append(values, value.String)
	}
	require.NoError(t, rows.Err())
	return values
}

// MariaIdent quotes a name.
func MariaIdent(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

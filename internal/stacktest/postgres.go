//go:build integration

package stacktest

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/stretchr/testify/require"
)

// Postgres is a PostgreSQL server of the stack.
type Postgres struct{ Host string }

// PostgresSource runs the newest release and PostgresDestination an older
// one.
var (
	PostgresSource      = Postgres{Host: "pg-src"}
	PostgresDestination = Postgres{Host: "pg-dst"}
)

// Target is a database of the server, or the server itself.
func (p Postgres) Target(database string) engine.Target {
	return Target(engine.PostgreSQL, p.Host, database)
}

// Conn connects straight to a database of the server, apart from siphon.
func (p Postgres) Conn(t *testing.T, database string) *pgx.Conn {
	t.Helper()
	conn, err := p.connect(Context(t), database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func (p Postgres) connect(ctx context.Context, database string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig("host=" + p.Host + " port=5432 user=" + User + " password=" + Password +
		" dbname=" + database + " sslmode=disable")
	if err != nil {
		return nil, err
	}
	return pgx.ConnectConfig(ctx, cfg)
}

// Reserve returns the name of a database of the test's own that is not
// there. It is dropped when the test ends.
func (p Postgres) Reserve(t *testing.T, suffix string) string {
	t.Helper()
	name := conformance.Name(t, suffix)
	drop := func(ctx context.Context) error {
		conn, err := p.connect(ctx, "postgres")
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close(ctx) }()
		_, err = conn.Exec(ctx, "DROP DATABASE IF EXISTS "+PostgresIdent(name)+" WITH (FORCE)")
		return err
	}
	require.NoError(t, drop(Context(t)))
	t.Cleanup(func() {
		ctx, cancel := cleanupContext()
		defer cancel()
		_ = drop(ctx)
	})
	return name
}

// Database makes a database of the test's own that holds fixtures, and
// returns its name. Its statistics are brought up to date, as tables are
// split by them.
func (p Postgres) Database(t *testing.T, suffix string, fixtures ...string) string {
	t.Helper()
	name := p.Reserve(t, suffix)
	_, err := p.Conn(t, "postgres").Exec(Context(t), "CREATE DATABASE "+PostgresIdent(name))
	require.NoError(t, err)
	if len(fixtures) == 0 {
		return name
	}
	conn := p.Conn(t, name)
	for _, fixture := range fixtures {
		sql, err := os.ReadFile(Fixture(t, "postgresql", fixture))
		require.NoError(t, err)
		_, err = conn.PgConn().Exec(Context(t), string(sql)).ReadAll()
		require.NoError(t, err, fixture)
	}
	_, err = conn.Exec(Context(t), "ANALYZE")
	require.NoError(t, err)
	return name
}

// PostgresIdent quotes a name.
func PostgresIdent(name string) string { return pgx.Identifier{name}.Sanitize() }

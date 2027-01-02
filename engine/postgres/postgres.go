// Package postgres is the PostgreSQL engine: a session of the pgx driver
// over an engine.Link, and a planner whose dumps are pg_dump for
// definitions and psql for rows, and whose loads are psql.
//
// Things to keep true:
//
//   - A session dials only through its link and looks no name up. Its settings
//     are parsed from a string that names every key the PG* environment,
//     ~/.pgpass or a service file could set, so none of them changes where or
//     how it logs in. The tools are given a password file of the plan's, or an
//     empty one, and the variables that could send them elsewhere emptied.
//   - Definitions are one pg_dump per section for the whole selection: only
//     pg_dump knows an order they load in. Everything the move creates is
//     dropped before anything is created, and never with CASCADE: a table that
//     something left out depends on fails the step.
//   - pg_dump only picks tables. With Spec.Others a dump is the whole database
//     less what is left out; without, the tables named and none of the types or
//     functions they need. Triggers go with their tables.
//   - Rows are read by psql's COPY: every pg_dump reads the whole catalog first,
//     and it can neither filter rows nor split a table. The session is read-only
//     on the server and sets what pg_dump sets for itself (rowSettings). A raw
//     Where must be one condition (enginekit.CheckFilters), and its COPY goes in
//     the extended protocol, so it cannot add statements that switch the session
//     back and write. The rows of a few tables stay pg_dump's (Facts.Extension,
//     Facts.Hashed).
//   - Sequences get their values once every row has been read, so none is behind
//     its rows. One that was at the destination before is never set back.
//   - A table is emptied with its partitions and children, unless some of them
//     were left out (Facts.Split). The tables of extensions are not emptied.
//   - Among its removals pg_dump --clean replaces a view that needs a primary key
//     with one that does not. Every rewrite of such a dump has the destination
//     make that from the view it has (readStandIn), if it has one.
//   - With rows filtered, foreign keys are added NOT VALID. A key to a table
//     that does not move is added in a block that lets the destination decide:
//     it must not fail the step that holds the primary keys and indexes too.
//   - Rows alone load into the destination's tables with its keys and triggers
//     in force: one table at a time, in foreign-key order, never split.
//   - Every load is one transaction that stops at its first error, so a step
//     that fails leaves nothing of itself.
//   - pg_dump 17 and later open with a setting older servers reject; every
//     rewrite replaces it, at the top of a dump only.
//   - A backup loads through restrict, so that psql runs none of its own
//     commands in it. That, like the \restrict lines of newer dumps, needs psql
//     17.6 or a release of other series from then on.
package postgres

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
)

// DefaultPort is the port a PostgreSQL server listens on.
const DefaultPort = 5432

// serverDatabase is the database a session on the server itself works in:
// every server has it. It is never listed.
const serverDatabase = "postgres"

// noSuchDatabase is the server's code for a database it does not have
// (invalid_catalog_name).
const noSuchDatabase = "3D000"

// socketPrefix is how libpq names a server's unix socket inside a
// directory; the port is appended. Every PostgreSQL client finds sockets by
// this name, given the directory as its host.
const socketPrefix = ".s.PGSQL."

// Engine is the PostgreSQL engine.
type Engine struct{}

// New returns the PostgreSQL engine.
func New() *Engine { return &Engine{} }

var _ engine.Engine = (*Engine)(nil)

// Kind is engine.PostgreSQL.
func (*Engine) Kind() engine.Kind { return engine.PostgreSQL }

// Caps declares what PostgreSQL does.
//
// Lock is not one of them: pg_dump always takes the lock it needs to read a
// table, and reads one state of it without blocking writers, so locking
// would change nothing and a request for it is refused rather than ignored.
func (*Engine) Caps() engine.Caps {
	return engine.Caps{
		Servers:        true,
		Network:        true,
		DefaultPort:    DefaultPort,
		Snapshot:       true,
		ParallelData:   true,
		CreateDatabase: true,
		Definers:       true,
		Others:         true,

		TriggersOfTables: true,
	}
}

// ToolSocket is libpq's name for a server's socket on port, so a socket
// served to the tools can be handed to them by its directory.
func (*Engine) ToolSocket(port int) string {
	if port == 0 {
		port = DefaultPort
	}
	return socketPrefix + strconv.Itoa(port)
}

// Planner returns the engine's planner.
func (*Engine) Planner() engine.Planner { return planner{} }

// Series is the major version of a server: servers of one differ in fixes
// only.
func (*Engine) Series(serverVersion string) []int {
	return enginekit.VersionNumbers(serverVersion, 1)
}

// CheckTool warns of a pg_dump older than the server, which it refuses to
// dump.
func (e *Engine) CheckTool(toolVersion, serverVersion string) []engine.Notice {
	tool, server := e.Series(toolVersion), e.Series(serverVersion)
	if tool == nil || server == nil || tool[0] >= server[0] {
		return nil
	}
	return []engine.Notice{{
		Code: engine.NoticeToolOlder, Subject: DumpTool,
		Text: fmt.Sprintf("pg_dump is of PostgreSQL %d and the server of %d; it refuses to dump a server newer than itself", tool[0], server[0]),
	}}
}

// connString is what a session's settings are parsed from. pgx merges the
// PG* environment and the user's ~/.pgpass and service file into whatever
// it parses, and a key named here is not taken from them, so nothing of
// the environment siphon runs in changes where or how a session logs in.
// Every field that matters is set again after parsing all the same. A
// PGSERVICE that names no service still fails it.
const connString = "host=postgresql port=5432 user=siphon dbname=postgres password='' passfile='' " +
	"sslmode=disable sslcertmode=disable sslkey='' sslcert='' sslrootcert='' sslpassword='' sslsni=0 " +
	"sslnegotiation=postgres connect_timeout=0 target_session_attrs=any channel_binding=prefer " +
	"min_protocol_version=3.0 max_protocol_version=3.0 " +
	"application_name=siphon options='' krbsrvname='' krbspn=''"

// Open starts a session over link, in database, or in the server's own
// database when database is empty.
//
// Every connection is the link's: the driver dials nothing itself and
// looks no name up, as the far side may be behind an SSH host. A link that
// is Preauthenticated takes any user, no password and no TLS.
// Otherwise the driver logs in as the link says, and over TCP asks for TLS
// first, takes the server's certificate as it is, and speaks in the clear
// to a server that has none (libpq's sslmode=prefer, which is what psql
// does too). A unix socket, and an SSH host's channel, carry no TLS, as
// they carry none for the tools.
func (e *Engine) Open(ctx context.Context, link engine.Link, database string) (engine.Session, error) {
	// The first connection is dialed here, so what it is decides whether
	// TLS is asked for. The driver is handed it, and dials the link again
	// only to try once more in the clear.
	first, err := link.Dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("postgresql: %w", err)
	}
	_, tcp := first.(*net.TCPConn)
	cfg, err := connConfig(link.Login(), database, tcp)
	if err != nil {
		_ = first.Close()
		return nil, err
	}
	var mu sync.Mutex
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
		mu.Lock()
		conn := first
		first = nil
		mu.Unlock()
		if conn != nil {
			return conn, nil
		}
		return link.Dial(ctx)
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	mu.Lock()
	if first != nil {
		_ = first.Close()
	}
	mu.Unlock()
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.Code == noSuchDatabase {
		return nil, fmt.Errorf("postgresql: %w: %s", engine.ErrNoSuchDatabase, database)
	}
	if err != nil {
		return nil, fmt.Errorf("postgresql: %w", err)
	}
	return &session{conn: conn}, nil
}

// connConfig is how a session logs in, to database (the server's own when
// empty), with TLS asked for when useTLS is set. It dials nothing: DialFunc is
// the caller's to set.
func connConfig(login engine.Login, database string, useTLS bool) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(connString)
	if err != nil {
		return nil, fmt.Errorf("postgresql: %w", err)
	}
	if database == "" {
		database = serverDatabase
	}
	cfg.Host, cfg.Port = "postgresql", DefaultPort
	cfg.Database = database
	cfg.User, cfg.Password = login.User, login.Password
	if login.Preauthenticated {
		// Any user will do, no password is asked for, and there is no TLS.
		cfg.Password, useTLS = "", false
		if cfg.User == "" {
			cfg.User = "siphon"
		}
	}
	cfg.TLSConfig, cfg.Fallbacks = nil, nil
	if useTLS {
		cfg.TLSConfig = unverifiedTLS()
		cfg.Fallbacks = []*pgconn.FallbackConfig{{Host: cfg.Host, Port: cfg.Port}}
	}
	cfg.ConnectTimeout = 0
	cfg.ValidateConnect, cfg.AfterConnect, cfg.AfterNetConnect = nil, nil, nil
	cfg.KerberosSrvName, cfg.KerberosSpn = "", ""
	cfg.OAuthTokenProvider = nil
	cfg.RuntimeParams = map[string]string{"application_name": "siphon"}
	// The name belongs to the far side, if to anyone, and is not looked up
	// here.
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("postgresql: a session dials only through its link")
	}
	return cfg, nil
}

// unverifiedTLS is the TLS a session speaks to a server that offers it over
// TCP. The certificate is not verified, as libpq's sslmode=prefer does not:
// a target names no certificate authority, and most servers have
// certificates of their own making.
func unverifiedTLS() *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // unverified on purpose, as sslmode=prefer
		MinVersion:         tls.VersionTLS12,
	}
}

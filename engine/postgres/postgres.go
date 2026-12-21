// Package postgres is the PostgreSQL engine: a session of the pgx driver
// over an engine.Link, and a planner whose dumps are pg_dump (and psql, for
// rows pg_dump cannot pick) and whose loads are psql.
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
)

// DefaultPort is the port a PostgreSQL server listens on.
const DefaultPort = 5432

// serverDatabase is the database a session on the server itself works in:
// every server has it. It is never listed.
const serverDatabase = "postgres"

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
func (*Engine) Planner() engine.Planner { return Planner{} }

// connString is what a session's settings are parsed from. pgx merges the
// PG* environment and the user's ~/.pgpass and service file into whatever
// it parses, and a key named here is not taken from them, so nothing of
// the environment siphon runs in changes where or how a session logs in.
// Every field that matters is set again after parsing all the same. As for
// the login proxy, a PGSERVICE that names no service still fails it.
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
// is Preauthenticated is an agent session: any user, no password, no TLS.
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
	if err != nil {
		return nil, fmt.Errorf("postgresql: %w", err)
	}
	return &Session{conn: conn}, nil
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
		// The agent logs in itself: any user will do, no password is asked
		// for, and its socket has no TLS.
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


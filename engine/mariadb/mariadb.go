// Package mariadb is the MariaDB engine (and MySQL's, as far as the two
// still agree): a session of the Go driver over an engine.Link, the facts
// a move of a MariaDB database needs, and the planner that turns a move
// into runs of mariadb-dump and mariadb.
package mariadb

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/jlrickert/siphon/engine"
)

// DefaultPort is where a MariaDB server listens when a target names no
// port.
const DefaultPort = 3306

// The client programs, by their canonical names. Older installations name
// them after MySQL's (ToolAliases).
const (
	DumpTool = "mariadb-dump"
	LoadTool = "mariadb"
)

// Engine is the MariaDB engine.
type Engine struct{}

// New returns the MariaDB engine.
func New() *Engine { return &Engine{} }

var _ engine.Engine = (*Engine)(nil)

// Kind is engine.MariaDB.
func (*Engine) Kind() engine.Kind { return engine.MariaDB }

// Caps declares what the engine does. It is the one place they are said.
func (*Engine) Caps() engine.Caps {
	return engine.Caps{
		Servers:        true,
		Network:        true,
		DefaultPort:    DefaultPort,
		Snapshot:       true,
		Lock:           true,
		ParallelData:   true,
		CreateDatabase: true,
		Definers:       true,
	}
}

// ToolSocket is empty: the client programs are told a socket's path, so
// its name does not matter.
func (*Engine) ToolSocket(int) string { return "" }

// ToolAliases returns the names the client programs had before MariaDB
// renamed them: the library's optional siphon.ToolAliaser.
func (*Engine) ToolAliases(tool string) []string {
	switch tool {
	case DumpTool:
		return []string{"mysqldump"}
	case LoadTool:
		return []string{"mysql"}
	}
	return nil
}

// Planner returns the engine's planner.
func (*Engine) Planner() engine.Planner { return Planner{} }

// Open starts a session of the Go driver in database, or on the server
// when database is empty. Every connection the driver makes is dialed
// through link, so an address only an SSH host can resolve is never
// looked up here.
func (*Engine) Open(_ context.Context, link engine.Link, database string) (engine.Session, error) {
	connector, err := mysql.NewConnector(driverConfig(link, database))
	if err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	return &session{db: sql.OpenDB(connector), database: database}, nil
}

// linkAddress is the address the driver is given. It never dials it: the
// link's dialer is used whatever the driver asks for.
const linkAddress = "siphon-link:3306"

// driverConfig is how the driver connects over link.
//
// There is no TLS over a link's dialer: the far end is a server reached
// directly, through an SSH host's channel, or an agent session's local
// socket, and the driver has no way to settle TLS that suits all three.
// An agent session takes any user and no password, as Login says.
func driverConfig(link engine.Link, database string) *mysql.Config {
	cfg := mysql.NewConfig()
	// The driver otherwise writes connection errors to stderr; they are
	// already returned to the caller.
	cfg.Logger = &mysql.NopLogger{}
	cfg.Net, cfg.Addr = "tcp", linkAddress
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return link.Dial(ctx) }
	cfg.TLS, cfg.TLSConfig = nil, ""
	cfg.DBName = database
	login := link.Login()
	cfg.User = login.User
	if !login.Preauthenticated {
		cfg.Passwd = login.Password
	}
	return cfg
}

// quoteIdent quotes a name as MariaDB writes it.
func quoteIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// quoteString writes a string literal that reads the same whatever the
// session's sql_mode says about backslashes.
func quoteString(text string) string {
	return "'" + strings.NewReplacer("'", "''", `\`, `\\`).Replace(text) + "'"
}

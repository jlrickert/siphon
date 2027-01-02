// Package mariadb is the MariaDB engine (and MySQL's, as far as the two
// still agree): a session of the Go driver over an engine.Link, the facts
// a move of a MariaDB database needs, and the planner that turns a move
// into runs of mariadb-dump and mariadb.
//
// Things to keep true:
//
//   - A program that logs in itself reads one option file, a plan file given
//     with --defaults-file first on its command line, and none of the user's.
//     The password goes there, never into MYSQL_PWD: given only that, clients
//     take the login for one without a password and stop verifying TLS. A
//     program on a session that is logged in already gets --no-defaults
//     --skip-ssl and no file at all.
//   - Every dump starts from --skip-opt and names each behaviour it wants.
//     Some defaults are outside that group and on: every step names --triggers
//     or --skip-triggers, and every step with rows --no-autocommit or
//     --skip-no-autocommit.
//   - Triggers follow the rows, so they do not fire while rows load. Views are
//     last, because they may call routines, and in one step: the dump first
//     creates a stand-in for each, so views that use each other load in any
//     order, and the step's Cleanup drops the views still a stand-in after a
//     load that stopped part way.
//   - Routines and events are dumped all together, and their DROP statements
//     are written only with --add-drop-table. A snapshot of triggers, routines
//     or events without tables names only the tables of its triggers: naming
//     none dumps every table, and with --triggers every table's triggers.
//     Older releases of the tool read every view for them too, so the views are
//     named to be ignored.
//   - Triggers, routines, events and views load with the client's --force, so
//     that one the server refuses does not take the others with it. The client
//     then exits with 0 whatever happened: only its error output says so
//     (Loader.Refused).
//   - What the server does not show a user it also does not mention. Inventory
//     goes by SHOW GRANTS to say of what there may be more (Unseen), and Facts
//     refuses routines whose code the user may not read.
//   - A destination has the code that moves read before anything does
//     (CheckLoad), by preparing it: from 10.6 on that parses a CREATE PROCEDURE
//     and the like, and neither makes anything nor takes a privilege.
//   - The first chunk of a split table loads before its others: a server that
//     finds a table empty loads it in bulk under a table lock, and chunks that
//     all find it empty deadlock.
//   - stripDefiner touches only lines that start with CREATE or a versioned
//     comment: the word also occurs in data and in routine bodies.
//   - Sequences are listed as tables. They are made before the tables that use
//     them, whose definitions lose the source database's name (localSequences),
//     and their values move apart from any rows and never back.
//   - Rows that are appended are not split: chunks are committed one by one.
//   - A read-only query is one of a few kinds of statement (checkReads): the
//     server's read-only transaction can be ended by a statement that is a
//     program of its own.
//   - A connection made read-only for a query is set back, or dropped, before
//     it is pooled.
//   - CreateDatabase does not look the names of character sets and collations
//     up first: 11.x lists utf8mb4_uca1400_ai_ci in no COLLATIONS row.
//   - Known losses, both the dump tool's, and both said in a notice: a FLOAT is
//     written with six digits, and a system-versioned table loses its history.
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

// The client programs, by their canonical names, and the names they had
// before MariaDB renamed them.
const (
	DumpTool = "mariadb-dump"
	LoadTool = "mariadb"
)

var dumpAliases, loadAliases = []string{"mysqldump"}, []string{"mysql"}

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

// Planner returns the engine's planner.
func (*Engine) Planner() engine.Planner { return planner{} }

// Open starts a session of the Go driver in database, or on the server
// when database is empty. Every connection the driver makes is dialed
// through link, so an address only an SSH host can resolve is never
// looked up here.
func (*Engine) Open(ctx context.Context, link engine.Link, database string) (engine.Session, error) {
	connector, err := mysql.NewConnector(driverConfig(link, database))
	if err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	db := sql.OpenDB(connector)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		if serverError(err, errUnknownDatabase) {
			return nil, fmt.Errorf("mariadb: %w: %s", engine.ErrNoSuchDatabase, database)
		}
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	return &session{db: db, database: database}, nil
}

// linkAddress is the address the driver is given. It never dials it: the
// link's dialer is used whatever the driver asks for.
const linkAddress = "siphon-link:3306"

// driverConfig is how the driver connects over link.
//
// There is no TLS over a link's dialer: the far end is a server reached
// directly, through an SSH host's channel, or a local socket that is logged
// in already, and the driver has no way to settle TLS that suits all three.
// A link that is logged in already takes any user and no password.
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

// unquoteIdent reads a name as the server quotes it.
func unquoteIdent(name string) string {
	if len(name) < 2 || name[0] != '`' && name[0] != '"' {
		return name
	}
	quote := name[:1]
	return strings.ReplaceAll(name[1:len(name)-1], quote+quote, quote)
}

// quoteString writes a string literal that reads the same whatever the
// session's sql_mode says about backslashes.
func quoteString(text string) string {
	return "'" + strings.NewReplacer("'", "''", `\`, `\\`).Replace(text) + "'"
}

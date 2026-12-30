// Package sqlite is the SQLite engine. A SQLite database is a file: there
// is no server, no user, no password and no SSH host. The Go driver is
// modernc.org/sqlite, and the client program is the sqlite3 shell, which
// both reads a database out and loads SQL in.
//
// Things to keep true:
//
//   - The driver opens the file itself, at the host path its link's tools are
//     given (engine.ToolAccess.Path), so it does not go through the runtime.
//     Opening a missing file makes an empty database: that is how a missing
//     destination is made, when the move runs. The library makes sure that a
//     file it only reads is there.
//   - A read-only query runs on a connection of its own to the file opened
//     mode=ro, with query_only on and an authorizer that denies ATTACH and
//     DETACH, so it can neither write nor reach another file (VACUUM INTO
//     included). Several statements in one query are refused, counted by the
//     state machine of sqlite3_complete: a trigger's body holds semicolons.
//   - Every shell is run with -init of an empty plan file, so the user's
//     ~/.sqliterc (which the shell finds through the password database, not
//     $HOME) cannot change a dump or a load, and with -safe and .timeout.
//   - Views come before triggers, so that a trigger on a view (INSTEAD OF)
//     finds it, and triggers after the rows, so they do not fire while they
//     load. A clear is a Prologue with foreign keys off, so clearing a parent
//     never cascades into a child left out.
//   - Definitions are read from sqlite_master by exact name, not with .schema,
//     whose argument is a LIKE pattern. Rows are printed with headers on, so
//     each INSERT names its columns.
//   - An AUTOINCREMENT counter moves with the rows and is never moved back.
//   - Known losses, both the shell's: text is cut at a NUL character, and a
//     definition loses its carriage returns.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
	sqlitedriver "modernc.org/sqlite"
)

// busyTimeout is how long, in milliseconds, a connection or the shell
// waits for another process's lock on the file before it gives up.
const busyTimeout = 10000

// Engine is the SQLite engine.
type Engine struct{}

// New returns the SQLite engine.
func New() *Engine { return &Engine{} }

var _ engine.Engine = (*Engine)(nil)

// Kind is engine.SQLite.
func (*Engine) Kind() engine.Kind { return engine.SQLite }

// Caps declares what SQLite does. A database is a file on this machine:
// no servers, no network. It has one writer, so there is nothing to run
// in parallel, and no definers. A snapshot is one read transaction on the
// source. A missing file is made when the move runs, never while it is
// prepared.
func (*Engine) Caps() engine.Caps {
	return engine.Caps{
		Snapshot:       true,
		CreateDatabase: true,
	}
}

// ToolSocket is empty: the tools open the file, not a socket.
func (*Engine) ToolSocket(int) string { return "" }

// CheckTool has nothing to say: any shell reads any file.
func (*Engine) CheckTool(string, string) []engine.Notice { return nil }

// Series is the major and minor version of the SQLite library.
func (*Engine) Series(serverVersion string) []int {
	return enginekit.VersionNumbers(serverVersion, 2)
}

// Planner returns the engine's planner.
func (*Engine) Planner() engine.Planner { return planner{} }

// Open starts a session on the file link's tools reach. database is
// ignored: the file is the database.
//
// A file that does not exist is made, as an empty database.
func (*Engine) Open(ctx context.Context, link engine.Link, _ string) (engine.Session, error) {
	path := link.Tools().Path
	if path == "" {
		return nil, errors.New("sqlite: the link gives no database file")
	}
	db, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		return nil, fmt.Errorf("sqlite: %w", err)
	}
	// The driver opens the file only when it is read, and only reading it
	// shows whether it is a database.
	var n int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&n); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: %s: %w", path, err)
	}
	return &session{db: db, path: path}, nil
}

// dsn is the driver's name for the file at path: read and write, creating
// it when it is missing, or read-only, which never creates it and refuses
// every write, also with query_only, for statements run on it.
func dsn(path string, readOnly bool) string {
	query := url.Values{}
	query.Set("mode", "rwc")
	if readOnly {
		query.Set("mode", "ro")
		query.Set("_query_only", "1")
	}
	query.Set("_busy_timeout", fmt.Sprint(busyTimeout))
	// Opaque and escaped, so that a '?' or '#' in the path is part of it.
	u := url.URL{Scheme: "file", Opaque: url.PathEscape(path), RawQuery: query.Encode()}
	return u.String()
}

type session struct {
	db   *sql.DB
	path string
}

var _ engine.Session = (*session)(nil)

// Version is the version of the SQLite library the driver is built on.
// The sqlite3 shell reads the file with its own copy.
func (s *session) Version(ctx context.Context) (string, error) {
	var version string
	if err := s.db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
		return "", fmt.Errorf("sqlite: reading the version: %w", err)
	}
	return version, nil
}

func (s *session) Close() error { return s.db.Close() }

// SameDatabase reports whether both sessions are on one file.
func (s *session) SameDatabase(_ context.Context, other engine.Session) (bool, error) {
	o, ok := other.(*session)
	if !ok {
		return false, nil
	}
	here, err := os.Stat(s.path)
	if err != nil {
		return false, fmt.Errorf("sqlite: %w", err)
	}
	there, err := os.Stat(o.path)
	if err != nil {
		return false, fmt.Errorf("sqlite: %w", err)
	}
	return os.SameFile(here, there), nil
}

// Databases is unsupported: a file holds one database.
func (s *session) Databases(context.Context) ([]engine.Database, error) {
	return nil, fmt.Errorf("sqlite: a file holds one database: %w", engine.ErrUnsupported)
}

// CreateDatabase is unsupported: a file is made by opening it.
func (s *session) CreateDatabase(context.Context, engine.Database) ([]engine.Notice, error) {
	return nil, fmt.Errorf("sqlite: a file is made by opening it: %w", engine.ErrUnsupported)
}

// DropDatabase is unsupported: a file is removed as a file.
func (s *session) DropDatabase(context.Context, string) error {
	return fmt.Errorf("sqlite: a file holds one database: %w", engine.ErrUnsupported)
}

// Query runs one statement. A read-only one runs on a connection of its
// own to the file opened read-only, with query_only on and ATTACH denied,
// so it can neither write nor read another file; the server refuses, not
// a reading of the statement.
func (s *session) Query(ctx context.Context, statement string, opts engine.QueryOptions) (*engine.QueryResult, error) {
	if n := countStatements(statement); n != 1 {
		if n == 0 {
			return nil, errors.New("sqlite: no statement to run")
		}
		return nil, errors.New("sqlite: one statement at a time: this holds several")
	}
	if !opts.ReadOnly {
		result, err := enginekit.RunStatement(ctx, s.db, statement, opts, text)
		if err != nil {
			return nil, fmt.Errorf("sqlite: %w", err)
		}
		return result, nil
	}

	db, err := sql.Open("sqlite", dsn(s.path, true))
	if err != nil {
		return nil, fmt.Errorf("sqlite: %w", err)
	}
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("sqlite: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Raw(denyAttach); err != nil {
		return nil, fmt.Errorf("sqlite: making the connection read-only: %w", err)
	}
	result, err := enginekit.RunStatement(ctx, conn, statement, opts, text)
	if err != nil {
		return nil, fmt.Errorf("sqlite: %w", err)
	}
	return result, nil
}

// denyAttach installs an authorizer on a driver connection that refuses
// ATTACH and DETACH and allows everything else.
func denyAttach(driverConn any) error {
	registerer, ok := driverConn.(sqlitedriver.AuthorizerRegisterer)
	if !ok {
		return fmt.Errorf("the driver's connection %T takes no authorizer", driverConn)
	}
	return registerer.RegisterAuthorizer(func(action sqlitedriver.AuthorizerActionCode, _, _, _, _ string) sqlitedriver.AuthorizerReturnCode {
		if action == sqlitedriver.AuthAttach || action == sqlitedriver.AuthDetach {
			return sqlitedriver.AuthorizerDeny
		}
		return sqlitedriver.AuthorizerOK
	})
}

// Inventory lists the file's tables, views and triggers, leaving out
// SQLite's own (sqlite_%). SQLite keeps no row estimates, so tables are
// counted when their sizes are asked for, which reads all of the file.
func (s *session) Inventory(ctx context.Context, opts engine.InventoryOptions) (*engine.Inventory, error) {
	inv := &engine.Inventory{}
	err := s.each(ctx, `
		SELECT type, name, tbl_name FROM sqlite_master
		WHERE type IN ('table', 'view', 'trigger') AND name NOT LIKE 'sqlite\_%' ESCAPE '\'
		ORDER BY name`, func(rows *sql.Rows) error {
		var kind, name, table string
		if err := rows.Scan(&kind, &name, &table); err != nil {
			return err
		}
		object := engine.Object{Name: name}
		switch kind {
		case "table":
			inv.Tables = append(inv.Tables, engine.Table{Object: object})
		case "view":
			inv.Views = append(inv.Views, object)
		case "trigger":
			inv.Triggers = append(inv.Triggers, engine.Trigger{Object: object, Table: engine.Object{Name: table}})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: listing objects: %w", err)
	}

	for i := range inv.Tables {
		table := &inv.Tables[i]
		err := s.each(ctx, `SELECT name, type, pk FROM pragma_table_info(?) ORDER BY cid`, func(rows *sql.Rows) error {
			var column engine.Column
			var pk int
			if err := rows.Scan(&column.Name, &column.Type, &pk); err != nil {
				return err
			}
			table.Columns = append(table.Columns, column)
			if pk > 0 {
				// pk is the column's place in the key, from 1.
				for len(table.PrimaryKey) < pk {
					table.PrimaryKey = append(table.PrimaryKey, "")
				}
				table.PrimaryKey[pk-1] = column.Name
			}
			return nil
		}, table.Name)
		if err != nil {
			return nil, fmt.Errorf("sqlite: reading the columns of %s: %w", table.Name, err)
		}
	}
	if opts.Sizes {
		return inv, s.measure(ctx, inv.Tables)
	}
	return inv, nil
}

// measure counts the rows of tables, and their bytes.
func (s *session) measure(ctx context.Context, tables []engine.Table) error {
	sizes := s.tableSizes(ctx)
	for i := range tables {
		table := &tables[i]
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM "+quoteIdent(table.Name)).Scan(&table.Rows); err != nil {
			return fmt.Errorf("sqlite: counting the rows of %s: %w", table.Name, err)
		}
		table.Bytes = sizes[table.Name]
	}
	return nil
}

// tableSizes returns the bytes each table's own pages take, as the dbstat
// table tells, or nothing when the library has no dbstat.
func (s *session) tableSizes(ctx context.Context) map[string]int64 {
	sizes := map[string]int64{}
	err := s.each(ctx, `SELECT name, sum(pgsize) FROM dbstat GROUP BY name`, func(rows *sql.Rows) error {
		var name string
		var size int64
		if err := rows.Scan(&name, &size); err != nil {
			return err
		}
		sizes[name] = size
		return nil
	})
	if err != nil {
		return map[string]int64{}
	}
	return sizes
}

// Facts are what the planner needs to know of the source beyond its
// inventory.
type Facts struct {
	// Indexed are the tables with indexes of their own (CREATE INDEX), not
	// only those SQLite makes for a constraint. Nil when not known: every
	// table is then planned an indexes step.
	Indexed map[string]bool
	// Sequenced are the tables with a row in sqlite_sequence: an
	// AUTOINCREMENT counter, which may be ahead of the largest key.
	Sequenced map[string]bool
	// Triggered are the tables that have triggers in the source. A move of
	// rows only, into tables that likely have them too, fires them.
	Triggered map[string]bool
	// Virtual are the virtual tables (CREATE VIRTUAL TABLE), whose own
	// tables (shadow tables) are tables of the inventory too.
	Virtual map[string]bool
}

// Facts reads which tables have indexes, AUTOINCREMENT counters, triggers,
// and which are virtual.
func (s *session) Facts(ctx context.Context, _ engine.Spec) (engine.Facts, error) {
	facts := Facts{Indexed: map[string]bool{}, Sequenced: map[string]bool{}, Triggered: map[string]bool{}, Virtual: map[string]bool{}}
	collect := func(into map[string]bool, query string) error {
		return s.each(ctx, query, func(rows *sql.Rows) error {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			into[name] = true
			return nil
		})
	}
	if err := collect(facts.Indexed, `SELECT DISTINCT tbl_name FROM sqlite_master WHERE type = 'index' AND sql IS NOT NULL`); err != nil {
		return nil, fmt.Errorf("sqlite: listing indexes: %w", err)
	}
	if err := collect(facts.Triggered, `SELECT DISTINCT tbl_name FROM sqlite_master WHERE type = 'trigger'`); err != nil {
		return nil, fmt.Errorf("sqlite: listing triggers: %w", err)
	}
	if err := collect(facts.Virtual, `SELECT name FROM sqlite_master WHERE type = 'table' AND sql LIKE 'CREATE VIRTUAL TABLE%'`); err != nil {
		return nil, fmt.Errorf("sqlite: listing virtual tables: %w", err)
	}
	var sequences int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence'`).Scan(&sequences); err != nil {
		return nil, fmt.Errorf("sqlite: reading sequences: %w", err)
	}
	if sequences > 0 {
		if err := collect(facts.Sequenced, `SELECT name FROM sqlite_sequence`); err != nil {
			return nil, fmt.Errorf("sqlite: reading sequences: %w", err)
		}
	}
	return facts, nil
}

// each runs query and calls row for every row, closing the rows before it
// returns.
func (s *session) each(ctx context.Context, query string, row func(*sql.Rows) error, args ...any) error {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := row(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// quoteIdent quotes a name as an SQL identifier.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// quoteLiteral quotes text as an SQL string.
func quoteLiteral(text string) string {
	return "'" + strings.ReplaceAll(text, "'", "''") + "'"
}

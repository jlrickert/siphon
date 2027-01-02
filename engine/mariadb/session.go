package mariadb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
	"github.com/jlrickert/siphon/internal/sqlclass"
)

// session is a pool of the Go driver's connections, every one dialed
// through the link it was opened over.
type session struct {
	db       *sql.DB
	database string
}

var (
	_ engine.Session     = (*session)(nil)
	_ engine.BrokenViews = (*session)(nil)
	_ engine.LoadChecker = (*session)(nil)
	_ engine.Executor    = (*session)(nil)
)

// Close closes the driver's connections. The link is its owner's to close.
func (s *session) Close() error { return s.db.Close() }

// SameDatabase takes a named lock on one session and looks for it from the
// other: only the server itself can know both. Names and versions of servers
// would not tell two copies of one apart.
func (s *session) SameDatabase(ctx context.Context, other engine.Session) (bool, error) {
	o, ok := other.(*session)
	if !ok {
		return false, nil
	}
	same, err := s.sameDatabase(ctx, o)
	if err != nil {
		return false, fmt.Errorf("mariadb: comparing the databases of two connections: %w", err)
	}
	return same, nil
}

func (s *session) sameDatabase(ctx context.Context, o *session) (bool, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }()
	lock := "'siphon-" + rand.Text() + "'"
	var taken, foldsCase bool
	var here, there string
	err = conn.QueryRowContext(ctx, "SELECT COALESCE(GET_LOCK("+lock+", 0), 0), @@lower_case_table_names <> 0, COALESCE(DATABASE(), '')").
		Scan(&taken, &foldsCase, &here)
	if err != nil {
		return false, err
	}
	if !taken {
		return false, errors.New("the server gave no lock")
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "DO RELEASE_LOCK("+lock+")") }()
	var held bool
	err = o.db.QueryRowContext(ctx, "SELECT IS_USED_LOCK("+lock+") IS NOT NULL, COALESCE(DATABASE(), '')").Scan(&held, &there)
	if err != nil {
		return false, err
	}
	return held && (here == there || foldsCase && strings.EqualFold(here, there)), nil
}

func (s *session) Version(ctx context.Context) (string, error) {
	var version string
	if err := s.db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
		return "", fmt.Errorf("mariadb: reading the version: %w", err)
	}
	return version, nil
}

// Query runs a statement on a connection of its own. For a read-only one
// the session is first told to make every transaction read-only, which also
// covers a statement that ends the transaction it is in, and the statement
// then runs in a READ ONLY transaction that is rolled back. The connection
// is set back to read-write before it goes back to the pool, and dropped
// when it cannot be: a result cut short leaves it broken.
func (s *session) Query(ctx context.Context, statement string, opts engine.QueryOptions) (*engine.QueryResult, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	defer func() { _ = conn.Close() }()
	restore, err := limitTime(ctx, conn, opts.Timeout)
	if err != nil {
		return nil, err
	}
	defer restore()
	if !opts.ReadOnly {
		result, err := enginekit.RunStatement(ctx, conn, statement, opts, text, nil)
		if err != nil {
			return nil, fmt.Errorf("mariadb: %w", err)
		}
		return result, nil
	}
	if err := checkReads(statement); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "SET SESSION TRANSACTION READ ONLY"); err != nil {
		return nil, fmt.Errorf("mariadb: making the session read-only: %w", err)
	}
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), "SET SESSION TRANSACTION READ WRITE"); err != nil {
			// A connection that may still be read-only is not given back to
			// the pool: database/sql closes one whose use ends in ErrBadConn.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := enginekit.RunStatement(ctx, tx, statement, opts, text, func() {
		_ = conn.Raw(func(c any) error { return c.(driver.Conn).Close() })
	})
	if err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	return result, nil
}

// The server's code for a system variable it does not have.
const unknownVariable = 1193

// limitTime has the server stop a statement on conn that takes longer than
// timeout, and returns what puts its own limit back. MySQL limits only what
// reads.
func limitTime(ctx context.Context, conn *sql.Conn, timeout time.Duration) (restore func(), err error) {
	if timeout <= 0 {
		return func() {}, nil
	}
	name := "max_statement_time"
	_, err = conn.ExecContext(ctx, fmt.Sprintf("SET SESSION %s = %.3f", name, max(0.001, timeout.Seconds())))
	var refused *mysql.MySQLError
	if errors.As(err, &refused) && refused.Number == unknownVariable {
		name = "max_execution_time"
		_, err = conn.ExecContext(ctx, fmt.Sprintf("SET SESSION %s = %d", name, max(1, timeout.Milliseconds())))
	}
	if err != nil {
		return nil, fmt.Errorf("mariadb: limiting the time of a statement: %w", err)
	}
	return func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "SET SESSION "+name+" = DEFAULT")
	}, nil
}

// keeping are the first words of statements that commit what came before them,
// and what they do themselves. CREATE TEMPORARY TABLE does not, and is not told
// apart.
var keeping = map[string]bool{
	"CREATE": true, "ALTER": true, "DROP": true, "RENAME": true, "TRUNCATE": true, "GRANT": true, "REVOKE": true, "SET": true,
	"ANALYZE": true, "OPTIMIZE": true, "REPAIR": true, "CHECK": true, "FLUSH": true, "LOCK": true, "UNLOCK": true, "CALL": true, "": true,
}

// killTimeout bounds asking the server to stop a statement.
const killTimeout = 5 * time.Second

// Execute implements engine.Executor. The statements run on a connection
// that commits nothing by itself, but the server does at each of keeping. A
// table of an engine without transactions (MyISAM, Aria) keeps what was
// written to it.
func (s *session) Execute(ctx context.Context, statements []string, opts engine.ExecuteOptions) (results []engine.QueryResult, err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	// What the statements set stays on the connection: it is not used again.
	// Closing it undoes what was not committed.
	defer func() {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	}()
	var id int64
	if err := conn.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&id); err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	if _, err := limitTime(ctx, conn, opts.Timeout); err != nil {
		return nil, err
	}
	together := len(statements) > 1
	if together {
		if _, err := conn.ExecContext(ctx, "SET autocommit = 0"); err != nil {
			return nil, fmt.Errorf("mariadb: %w", err)
		}
	}
	kept := false
	for i, statement := range statements {
		kept = kept || together && i > 0 && keeping[sqlclass.Keyword(statement)]
		result, err := execute(ctx, conn, statement, opts.Query())
		if err != nil {
			if ctx.Err() != nil {
				// The server does not see that nobody waits any more.
				s.kill(ctx, id)
			}
			return nil, &engine.StatementError{Statement: i + 1, Kept: kept, Err: fmt.Errorf("mariadb: %w", err)}
		}
		results = append(results, *result)
		kept = kept || together && keeping[sqlclass.Keyword(statement)]
	}
	if together {
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return nil, &engine.StatementError{Statement: len(statements) + 1, Kept: kept, Err: fmt.Errorf("mariadb: committing: %w", err)}
		}
	}
	return results, nil
}

// execute runs one statement, for its rows and for how many it changed: which
// of the two it is for, only the server can tell.
func execute(ctx context.Context, conn *sql.Conn, statement string, opts engine.QueryOptions) (*engine.QueryResult, error) {
	result, err := enginekit.RunStatement(ctx, conn, statement, opts, text, nil)
	if err != nil {
		return nil, err
	}
	var changed int64
	if err := conn.QueryRowContext(ctx, "SELECT ROW_COUNT()").Scan(&changed); err != nil {
		return nil, err
	}
	result.Affected = max(0, changed)
	return result, nil
}

// kill stops what connection id runs.
func (s *session) kill(ctx context.Context, id int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killTimeout)
	defer cancel()
	_, _ = s.db.ExecContext(ctx, fmt.Sprintf("KILL QUERY %d", id))
}

// reading are the first words of the statements a read-only query may be.
var reading = map[string]bool{
	"SELECT": true, "WITH": true, "VALUES": true, "TABLE": true, "SHOW": true, "EXPLAIN": true, "DESCRIBE": true, "DESC": true,
}

var writesFile = regexp.MustCompile(`(?i)\b(OUTFILE|DUMPFILE)\b`)

// checkReads refuses a statement for a read-only query unless it is of a kind
// that only reads. The server's read-only transaction is not enough: one
// statement can be a whole program (BEGIN NOT ATOMIC ..., CALL, EXECUTE
// IMMEDIATE) that ends the transaction and starts another, and SELECT can
// write a file on the server.
func checkReads(statement string) error {
	if !reading[sqlclass.Keyword(statement)] {
		return fmt.Errorf("mariadb: %w: a read-only query is a SELECT, WITH, VALUES, TABLE, SHOW, EXPLAIN or DESCRIBE statement", engine.ErrReadOnly)
	}
	if strings.Contains(statement, "/*!") || strings.Contains(statement, "/*M!") {
		// What the server reads in it is not what it seems to say here.
		return fmt.Errorf("mariadb: %w: a read-only query may not hold a comment the server runs (/*! */)", engine.ErrReadOnly)
	}
	if writesFile.MatchString(statement) {
		return fmt.Errorf("mariadb: %w: a read-only query may not write a file on the server (OUTFILE, DUMPFILE)", engine.ErrReadOnly)
	}
	return nil
}

// text renders a value the driver returned.
func text(value any) string {
	switch v := value.(type) {
	case nil:
		return engine.NullText
	case []byte:
		return string(v)
	case string:
		return v
	case time.Time:
		return v.Format("2006-01-02 15:04:05.999999999Z07:00")
	}
	return fmt.Sprint(value)
}

// Inventory lists what the database holds. Rows and Bytes are the server's
// own estimates, which cost nothing, so they are always there.
func (s *session) Inventory(ctx context.Context, _ engine.InventoryOptions) (*engine.Inventory, error) {
	// One connection for the whole inventory, so DATABASE() means the same
	// in every query.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	defer func() { _ = conn.Close() }()

	inv := &engine.Inventory{Tables: []engine.Table{}, Views: []engine.Object{}, Routines: []engine.Routine{},
		Triggers: []engine.Trigger{}, Events: []engine.Object{}}
	primaryKeys := map[string][]string{}
	err = each(ctx, conn, "listing primary keys", `
		SELECT TABLE_NAME, COLUMN_NAME
		FROM information_schema.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA = DATABASE() AND CONSTRAINT_NAME = 'PRIMARY'
		ORDER BY TABLE_NAME, ORDINAL_POSITION`, func(rows *sql.Rows) error {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return err
		}
		primaryKeys[table] = append(primaryKeys[table], column)
		return nil
	})
	if err != nil {
		return nil, err
	}
	columns := map[string][]engine.Column{}
	err = each(ctx, conn, "listing columns", `
		SELECT TABLE_NAME, COLUMN_NAME, COLUMN_TYPE
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE()
		ORDER BY TABLE_NAME, ORDINAL_POSITION`, func(rows *sql.Rows) error {
		var table, name, typ string
		if err := rows.Scan(&table, &name, &typ); err != nil {
			return err
		}
		columns[table] = append(columns[table], engine.Column{Name: name, Type: typ})
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = each(ctx, conn, "listing tables", `
		SELECT TABLE_NAME, TABLE_TYPE, COALESCE(TABLE_ROWS, 0), COALESCE(DATA_LENGTH + INDEX_LENGTH, 0)
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE()
		ORDER BY TABLE_NAME`, func(rows *sql.Rows) error {
		var name, kind string
		var estimate, bytes int64
		if err := rows.Scan(&name, &kind, &estimate, &bytes); err != nil {
			return err
		}
		if kind == "VIEW" {
			inv.Views = append(inv.Views, engine.Object{Name: name})
			return nil
		}
		inv.Tables = append(inv.Tables, engine.Table{
			Object: engine.Object{Name: name}, Rows: estimate, Bytes: bytes,
			PrimaryKey: primaryKeys[name], Columns: columns[name],
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = each(ctx, conn, "listing routines", `
		SELECT ROUTINE_NAME, ROUTINE_TYPE
		FROM information_schema.ROUTINES
		WHERE ROUTINE_SCHEMA = DATABASE()
		ORDER BY ROUTINE_TYPE, ROUTINE_NAME`, func(rows *sql.Rows) error {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return err
		}
		routineType := engine.Function
		if kind == "PROCEDURE" {
			routineType = engine.Procedure
		}
		inv.Routines = append(inv.Routines, engine.Routine{Object: engine.Object{Name: name}, Type: routineType})
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = each(ctx, conn, "listing triggers", `
		SELECT TRIGGER_NAME, EVENT_OBJECT_TABLE
		FROM information_schema.TRIGGERS
		WHERE TRIGGER_SCHEMA = DATABASE()
		ORDER BY TRIGGER_NAME`, func(rows *sql.Rows) error {
		var name, table string
		if err := rows.Scan(&name, &table); err != nil {
			return err
		}
		inv.Triggers = append(inv.Triggers, engine.Trigger{Object: engine.Object{Name: name}, Table: engine.Object{Name: table}})
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = each(ctx, conn, "listing events", `
		SELECT EVENT_NAME
		FROM information_schema.EVENTS
		WHERE EVENT_SCHEMA = DATABASE()
		ORDER BY EVENT_NAME`, func(rows *sql.Rows) error {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		inv.Events = append(inv.Events, engine.Object{Name: name})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if inv.Unseen, err = s.unseen(ctx, conn, inv.Tables); err != nil {
		return nil, err
	}
	return inv, nil
}

// each runs query and calls do for every row; what says what the query is
// for, in an error.
func each(ctx context.Context, db enginekit.Statements, what, query string, do func(*sql.Rows) error, args ...any) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("mariadb: %s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := do(rows); err != nil {
			return fmt.Errorf("mariadb: %s: %w", what, err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("mariadb: %s: %w", what, err)
	}
	return nil
}

// systemDatabases are the server's own, never listed.
var systemDatabases = []string{"information_schema", "mysql", "performance_schema", "sys"}

// Databases lists the databases the user can see, with their size.
func (s *session) Databases(ctx context.Context) ([]engine.Database, error) {
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(systemDatabases)), ", ")
	args := make([]any, len(systemDatabases))
	for i, name := range systemDatabases {
		args[i] = name
	}
	databases := []engine.Database{}
	err := each(ctx, s.db, "listing databases", `
		SELECT s.SCHEMA_NAME, s.DEFAULT_CHARACTER_SET_NAME, s.DEFAULT_COLLATION_NAME,
		       COALESCE(SUM(t.DATA_LENGTH + t.INDEX_LENGTH), 0)
		FROM information_schema.SCHEMATA s
		LEFT JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = s.SCHEMA_NAME
		WHERE s.SCHEMA_NAME NOT IN (`+placeholders+`)
		GROUP BY s.SCHEMA_NAME, s.DEFAULT_CHARACTER_SET_NAME, s.DEFAULT_COLLATION_NAME
		ORDER BY s.SCHEMA_NAME`, func(rows *sql.Rows) error {
		var db engine.Database
		if err := rows.Scan(&db.Name, &db.Charset, &db.Collation, &db.Size); err != nil {
			return err
		}
		databases = append(databases, db)
		return nil
	}, args...)
	if err != nil {
		return nil, err
	}
	return databases, nil
}

// The server's errors for a database, a character set or a collation it
// does not have.
const (
	errUnknownDatabase   = 1049
	errUnknownCharset    = 1115
	errUnknownCollation  = 1273
	errCollationMismatch = 1253
)

// CreateDatabase makes the database with db's character set and collation.
// A server that does not have them (a collation of a newer release) is
// asked again without them, and the notice says what was not kept: the
// server's own default is used instead.
func (s *session) CreateDatabase(ctx context.Context, db engine.Database) ([]engine.Notice, error) {
	if db.Name == "" {
		return nil, errors.New("mariadb: a database needs a name")
	}
	create := func(charset, collation string) error {
		statement := "CREATE DATABASE " + quoteIdent(db.Name)
		if charset != "" {
			statement += " CHARACTER SET " + quoteString(charset)
		}
		if collation != "" {
			statement += " COLLATE " + quoteString(collation)
		}
		_, err := s.db.ExecContext(ctx, statement)
		return err
	}
	charset, collation := db.Charset, db.Collation
	if charset == "" {
		collation = ""
	}
	var notices []engine.Notice
	err := create(charset, collation)
	if collation != "" && (serverError(err, errUnknownCollation) || serverError(err, errCollationMismatch)) {
		notices = append(notices, engine.Notice{
			Code: engine.NoticeCollationNotKept, Subject: db.Name,
			Text: fmt.Sprintf("database %s: this server has no collation %s for %s; it gets the default of %s", db.Name, collation, charset, charset),
		})
		err = create(charset, "")
	}
	if charset != "" && serverError(err, errUnknownCharset) {
		notices = append(notices, engine.Notice{
			Code: engine.NoticeCharsetNotKept, Subject: db.Name,
			Text: fmt.Sprintf("database %s: this server has no character set %s; it gets the server's default", db.Name, charset),
		})
		err = create("", "")
	}
	if err != nil {
		return nil, fmt.Errorf("mariadb: creating database %s: %w", db.Name, err)
	}
	return notices, nil
}

// DropDatabase drops the database.
func (s *session) DropDatabase(ctx context.Context, name string) error {
	if name == "" || slices.ContainsFunc(systemDatabases, func(own string) bool { return strings.EqualFold(own, name) }) {
		return fmt.Errorf("mariadb: %q is not a database to drop", name)
	}
	if _, err := s.db.ExecContext(ctx, "DROP DATABASE "+quoteIdent(name)); err != nil {
		return fmt.Errorf("mariadb: dropping database %s: %w", name, err)
	}
	return nil
}

// The server's errors for a view it can no longer read: a table, column or
// function it uses is not there, or not for its definer; or its definer is not.
const (
	viewInvalid   = 1356
	noSuchDefiner = 1449
)

// BrokenViews asks for the columns of each view, as the dump tool does. No
// list the server has of its views says which it can no longer read.
func (s *session) BrokenViews(ctx context.Context, views []engine.Object) ([]engine.BrokenView, error) {
	var broken []engine.BrokenView
	for _, view := range views {
		err := each(ctx, s.db, "reading view "+view.Name, "SHOW FIELDS FROM "+quoteIdent(view.Name), func(*sql.Rows) error { return nil })
		switch {
		case serverError(err, viewInvalid):
			broken = append(broken, engine.BrokenView{Object: view, Why: "something it uses is gone"})
		case serverError(err, noSuchDefiner):
			broken = append(broken, engine.BrokenView{Object: view, Why: "the user that owns it, or a function it uses, is gone; make that again as one that exists"})
		case err != nil:
			return nil, err
		}
	}
	return broken, nil
}

// serverError reports whether err is the server's error number.
func serverError(err error, number uint16) bool {
	var serverErr *mysql.MySQLError
	return errors.As(err, &serverErr) && serverErr.Number == number
}

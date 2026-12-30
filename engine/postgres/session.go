package postgres

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/sqlclass"
)

// closeTimeout bounds telling the server a session ends.
const closeTimeout = 5 * time.Second

// session is a connection of the pgx driver over a link. One statement runs
// at a time.
type session struct {
	mu   sync.Mutex
	conn *pgx.Conn
}

var (
	_ engine.Session  = (*session)(nil)
	_ engine.Executor = (*session)(nil)
)

// errInTransaction refuses a read-only statement on a session that is in a
// transaction already.
var errInTransaction = errors.New("a read-only statement needs a session outside a transaction; this one is in one")

// Close ends the session.
func (s *session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	return s.conn.Close(ctx)
}

// Version is the server's version as it reports it (17.6 (Debian ...)).
func (s *session) Version(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var version string
	if err := s.conn.QueryRow(ctx, "SHOW server_version").Scan(&version); err != nil {
		return "", fmt.Errorf("postgresql: reading version: %w", err)
	}
	return version, nil
}

// SameDatabase takes an advisory lock in one session and tries for it in
// the other. Such a lock is a database's own, so only two sessions on one
// database contend for it.
func (s *session) SameDatabase(ctx context.Context, other engine.Session) (bool, error) {
	o, ok := other.(*session)
	if !ok || o == s {
		return ok, nil
	}
	same, err := s.sameDatabase(ctx, o)
	if err != nil {
		return false, fmt.Errorf("postgresql: comparing the databases of two connections: %w", err)
	}
	return same, nil
}

func (s *session) sameDatabase(ctx context.Context, o *session) (same bool, err error) {
	var key int64
	if err := binary.Read(rand.Reader, binary.LittleEndian, &key); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o.mu.Lock()
	defer o.mu.Unlock()
	tx, err := s.conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, tx.Rollback(context.WithoutCancel(ctx))) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", key); err != nil {
		return false, err
	}
	var free bool
	if err := o.conn.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", key).Scan(&free); err != nil {
		return false, err
	}
	return !free, nil
}

// reading are the first words of the statements a read-only query may be. Those
// that are programs (DO, CALL) are not among them: a READ ONLY transaction does
// not keep a superuser's from writing files or running programs on the server.
// Nor does it a superuser's functions in a SELECT, which nothing here can tell
// apart: a login that must only read has to be no superuser.
var reading = map[string]bool{"SELECT": true, "WITH": true, "VALUES": true, "TABLE": true, "SHOW": true, "EXPLAIN": true}

// Query runs one statement and returns what it gave as the server writes
// it in text.
//
// A read-only one runs in a READ ONLY transaction that is rolled back. The
// statement goes alone in the extended protocol, which refuses several, so
// it cannot first switch the transaction back. A session in a transaction
// already (an earlier statement began one) is refused it: BEGIN would only
// warn, and the statement run in that transaction.
func (s *session) Query(ctx context.Context, statement string, opts engine.QueryOptions) (*engine.QueryResult, error) {
	if sqlclass.Keyword(statement) == "COPY" {
		// Its rows go over the connection in a form of their own, which
		// nobody here would send or read.
		return nil, fmt.Errorf("postgresql: COPY: %w", engine.ErrUnsupported)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pg := s.conn.PgConn()
	if !opts.ReadOnly {
		restore, err := limitTime(ctx, pg, "SET", opts.Timeout)
		if err != nil {
			return nil, err
		}
		defer restore()
		return runStatement(ctx, pg, statement, opts)
	}
	if !reading[sqlclass.Keyword(statement)] {
		return nil, fmt.Errorf("postgresql: %w: a read-only query is a SELECT, WITH, VALUES, TABLE, SHOW or EXPLAIN statement", engine.ErrReadOnly)
	}
	if pg.TxStatus() != 'I' {
		return nil, fmt.Errorf("postgresql: %w", errInTransaction)
	}
	if err := pg.Exec(ctx, "BEGIN READ ONLY").Close(); err != nil {
		return nil, fmt.Errorf("postgresql: %w", err)
	}
	// The time limit is the transaction's, and goes with it.
	_, err := limitTime(ctx, pg, "SET LOCAL", opts.Timeout)
	var result *engine.QueryResult
	if err == nil {
		result, err = runStatement(ctx, pg, statement, opts)
	}
	// Whatever the statement did to the transaction, nothing of it stays.
	// Cancelling a statement can reach the server late and hit this one.
	rollbackErr := pg.Exec(context.WithoutCancel(ctx), "ROLLBACK").Close()
	if rollbackErr != nil && pg.TxStatus() != 'I' {
		rollbackErr = pg.Exec(context.WithoutCancel(ctx), "ROLLBACK").Close()
	}
	if err != nil {
		return nil, err
	}
	if rollbackErr != nil {
		return nil, fmt.Errorf("postgresql: ending the read-only transaction: %w", rollbackErr)
	}
	return result, nil
}

// limitTime has the server stop a statement that takes longer than timeout,
// with set (SET or SET LOCAL), and returns what puts its own limit back.
func limitTime(ctx context.Context, pg *pgconn.PgConn, set string, timeout time.Duration) (restore func(), err error) {
	if timeout <= 0 {
		return func() {}, nil
	}
	if err := pg.Exec(ctx, fmt.Sprintf("%s statement_timeout = %d", set, max(1, timeout.Milliseconds()))).Close(); err != nil {
		return nil, fmt.Errorf("postgresql: limiting the time of a statement: %w", err)
	}
	return func() { _ = pg.Exec(context.WithoutCancel(ctx), "RESET statement_timeout").Close() }, nil
}

// errTransactionEnded is what a statement did that has no business to.
var errTransactionEnded = errors.New("it ended the transaction that the statements run in")

// Execute implements engine.Executor. Everything a statement does in a
// transaction is undone with it here, changes of tables too, but for what
// leaves the database, such as COPY to a file on the server or dblink, and
// the values sequences gave out.
func (s *session) Execute(ctx context.Context, statements []string, opts engine.ExecuteOptions) (results []engine.QueryResult, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pg := s.conn.PgConn()
	if pg.TxStatus() != 'I' {
		return nil, fmt.Errorf("postgresql: %w", errInTransaction)
	}
	restore, err := limitTime(ctx, pg, "SET", opts.Timeout)
	if err != nil {
		return nil, err
	}
	defer restore()
	together := len(statements) > 1
	if together {
		if err := pg.Exec(ctx, "BEGIN").Close(); err != nil {
			return nil, fmt.Errorf("postgresql: %w", err)
		}
	}
	defer func() {
		if pg.TxStatus() != 'I' {
			// When this fails the connection is gone, and the transaction too.
			_ = pg.Exec(context.WithoutCancel(ctx), "ROLLBACK").Close()
		}
	}()
	for i, statement := range statements {
		if sqlclass.Keyword(statement) == "COPY" {
			return nil, &engine.StatementError{Statement: i + 1, Err: fmt.Errorf("postgresql: COPY: %w", engine.ErrUnsupported)}
		}
		result, err := runStatement(ctx, pg, statement, opts.Query())
		ended := together && pg.TxStatus() == 'I'
		if err == nil && ended {
			err = fmt.Errorf("postgresql: %w", errTransactionEnded)
		}
		if err != nil {
			return nil, &engine.StatementError{Statement: i + 1, Kept: ended, Err: err}
		}
		results = append(results, *result)
	}
	if together {
		// What was put off to the end, such as a deferred foreign key, fails
		// here.
		if err := pg.Exec(ctx, "COMMIT").Close(); err != nil {
			return nil, &engine.StatementError{Statement: len(statements) + 1, Err: fmt.Errorf("postgresql: committing: %w", err)}
		}
	}
	return results, nil
}

// cancelTimeout bounds asking the server to stop a statement.
const cancelTimeout = 5 * time.Second

// runStatement runs one statement and reads its rows, as text, up to
// opts.MaxRows and opts.MaxBytes. A read-only statement with more is stopped at the server; one
// that may write is read to its end.
func runStatement(ctx context.Context, pg *pgconn.PgConn, statement string, opts engine.QueryOptions) (*engine.QueryResult, error) {
	reader := pg.ExecParams(ctx, statement, nil, nil, nil, nil)
	result := &engine.QueryResult{Columns: []string{}, Rows: [][]string{}}
	for _, field := range reader.FieldDescriptions() {
		result.Columns = append(result.Columns, field.Name)
	}
	stopped, bytes := false, 0
	for reader.NextRow() {
		if result.Truncated {
			continue
		}
		values := reader.Values()
		for _, value := range values {
			bytes += len(value)
		}
		if opts.MaxRows > 0 && len(result.Rows) >= opts.MaxRows || opts.MaxBytes > 0 && bytes > opts.MaxBytes {
			result.Truncated = true
			if opts.ReadOnly {
				// What is on its way is read, and thrown away. A request to
				// stop that fails leaves the whole result to be.
				cancelCtx, cancel := context.WithTimeout(ctx, cancelTimeout)
				stopped = pg.CancelRequest(cancelCtx) == nil
				cancel()
			}
			continue
		}
		row := make([]string, len(values))
		for i, value := range values {
			if value == nil {
				row[i] = engine.NullText
			} else {
				row[i] = string(value)
			}
		}
		result.Rows = append(result.Rows, row)
	}
	tag, err := reader.Close()
	var refused *pgconn.PgError
	if stopped && errors.As(err, &refused) && refused.Code == queryCanceled {
		return result, nil
	}
	if err != nil {
		return nil, fmt.Errorf("postgresql: %w", err)
	}
	if opts.Write || tag.Insert() || tag.Update() || tag.Delete() || strings.HasPrefix(tag.String(), "MERGE") {
		result.Affected = tag.RowsAffected()
	}
	return result, nil
}

// queryCanceled is the server's code for a statement stopped on request.
const queryCanceled = "57014"

// userSchemas filters out PostgreSQL's own schemas.
const userSchemas = `n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg\_toast%' AND n.nspname NOT LIKE 'pg\_temp%'`

// defaultSchema is the schema whose objects are named without one.
const defaultSchema = "public"

// object names something in a schema, leaving the default schema out.
func object(schema, name string) engine.Object {
	if schema == defaultSchema {
		schema = ""
	}
	return engine.Object{Schema: schema, Name: name}
}

// Inventory lists the database's tables, views, routines and triggers.
// PostgreSQL has no events. Rows are the server's estimates and Bytes what
// its files take, so they are always there.
func (s *session) Inventory(ctx context.Context, _ engine.InventoryOptions) (*engine.Inventory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inv := &engine.Inventory{}

	primaryKeys, err := s.primaryKeys(ctx)
	if err != nil {
		return nil, err
	}
	columns, err := s.columns(ctx)
	if err != nil {
		return nil, err
	}
	parents, err := s.parents(ctx)
	if err != nil {
		return nil, err
	}

	// relkind: r table, p partitioned table, v view, m materialized view.
	// A table the server has not counted yet (reltuples -1) is estimated by
	// its live rows, which the statistics count as rows go in.
	err = s.each(ctx, `
		SELECT n.nspname, c.relname, c.relkind::text,
		       CASE WHEN c.reltuples < 0 THEN coalesce(pg_stat_get_live_tuples(c.oid), 0)
		            ELSE c.reltuples::bigint END,
		       CASE WHEN c.relkind IN ('r', 'm') THEN pg_total_relation_size(c.oid) ELSE 0 END
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p', 'v', 'm') AND `+userSchemas+`
		ORDER BY n.nspname, c.relname`, func(rows pgx.Rows) error {
		var schema, name, kind string
		var estimate, bytes int64
		if err := rows.Scan(&schema, &name, &kind, &estimate, &bytes); err != nil {
			return err
		}
		o := object(schema, name)
		if kind == "v" || kind == "m" {
			inv.Views = append(inv.Views, o)
			return nil
		}
		inv.Tables = append(inv.Tables, engine.Table{
			Object: o, Rows: max(estimate, 0), Bytes: bytes,
			PrimaryKey: primaryKeys[o], Columns: columns[o], Parents: parents[o],
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing tables: %w", err)
	}

	// prokind: f function, p procedure. Aggregates and window functions are
	// left out, as are functions that belong to an extension.
	err = s.each(ctx, `
		SELECT n.nspname, p.proname, p.prokind::text
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE p.prokind IN ('f', 'p') AND `+userSchemas+`
		  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = p.oid AND d.deptype = 'e')
		ORDER BY n.nspname, p.proname`, func(rows pgx.Rows) error {
		var schema, name, kind string
		if err := rows.Scan(&schema, &name, &kind); err != nil {
			return err
		}
		routineType := engine.Function
		if kind == "p" {
			routineType = engine.Procedure
		}
		inv.Routines = append(inv.Routines, engine.Routine{Object: object(schema, name), Type: routineType})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing routines: %w", err)
	}

	inv.Triggers, err = s.triggers(ctx)
	if err != nil {
		return nil, err
	}
	return inv, nil
}

// triggers lists the triggers of user tables, less the server's own (those
// behind foreign keys).
func (s *session) triggers(ctx context.Context) ([]engine.Trigger, error) {
	var triggers []engine.Trigger
	err := s.each(ctx, `
		SELECT n.nspname, t.tgname, c.relname
		FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT t.tgisinternal AND `+userSchemas+`
		ORDER BY n.nspname, c.relname, t.tgname`, func(rows pgx.Rows) error {
		var schema, name, table string
		if err := rows.Scan(&schema, &name, &table); err != nil {
			return err
		}
		triggers = append(triggers, engine.Trigger{Object: object(schema, name), Table: object(schema, table)})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing triggers: %w", err)
	}
	return triggers, nil
}

// primaryKeys returns each table's primary key columns in key order.
func (s *session) primaryKeys(ctx context.Context) (map[engine.Object][]string, error) {
	keys := map[engine.Object][]string{}
	err := s.each(ctx, `
		SELECT n.nspname, c.relname, a.attname
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
		WHERE i.indisprimary AND `+userSchemas+`
		ORDER BY n.nspname, c.relname, k.ord`, func(rows pgx.Rows) error {
		var schema, table, column string
		if err := rows.Scan(&schema, &table, &column); err != nil {
			return err
		}
		o := object(schema, table)
		keys[o] = append(keys[o], column)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing primary keys: %w", err)
	}
	return keys, nil
}

// parents returns the tables each table is a partition or a child of, its
// parents' parents included.
func (s *session) parents(ctx context.Context) (map[engine.Object][]engine.Object, error) {
	parents := map[engine.Object][]engine.Object{}
	err := s.each(ctx, `
		WITH RECURSIVE up (relid, parent) AS (
			SELECT inhrelid, inhparent FROM pg_inherits
			UNION
			SELECT up.relid, i.inhparent FROM up JOIN pg_inherits i ON i.inhrelid = up.parent
		)
		SELECT n.nspname, c.relname, pn.nspname, p.relname
		FROM up
		JOIN pg_class c ON c.oid = up.relid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_class p ON p.oid = up.parent
		JOIN pg_namespace pn ON pn.oid = p.relnamespace
		WHERE c.relkind IN ('r', 'p') AND `+userSchemas+`
		ORDER BY n.nspname, c.relname, pn.nspname, p.relname`, func(rows pgx.Rows) error {
		var schema, table, parentSchema, parent string
		if err := rows.Scan(&schema, &table, &parentSchema, &parent); err != nil {
			return err
		}
		o := object(schema, table)
		parents[o] = append(parents[o], object(parentSchema, parent))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing partitions and children: %w", err)
	}
	return parents, nil
}

// columns returns each table's columns in declaration order, with their
// types as format_type writes them.
func (s *session) columns(ctx context.Context) (map[engine.Object][]engine.Column, error) {
	columns := map[engine.Object][]engine.Column{}
	err := s.each(ctx, `
		SELECT n.nspname, c.relname, a.attname, format_type(a.atttypid, a.atttypmod)
		FROM pg_attribute a
		JOIN pg_class c ON c.oid = a.attrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE a.attnum > 0 AND NOT a.attisdropped AND c.relkind IN ('r', 'p') AND `+userSchemas+`
		ORDER BY n.nspname, c.relname, a.attnum`, func(rows pgx.Rows) error {
		var schema, table, name, typ string
		if err := rows.Scan(&schema, &table, &name, &typ); err != nil {
			return err
		}
		o := object(schema, table)
		columns[o] = append(columns[o], engine.Column{Name: name, Type: typ})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing columns: %w", err)
	}
	return columns, nil
}

// each runs query and calls row for every row it returns. The caller holds
// s.mu.
func (s *session) each(ctx context.Context, query string, row func(pgx.Rows) error, args ...any) error {
	rows, err := s.conn.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Databases lists the databases that take connections, leaving out
// templates and postgres, which every server has for reaching itself. A
// database's size is known only where the user may connect. One dropped
// while it is listed has no size (pg_database_size is NULL for it) and is
// listed as empty rather than failing the list.
func (s *session) Databases(ctx context.Context) ([]engine.Database, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var databases []engine.Database
	err := s.each(ctx, `
		SELECT datname, pg_encoding_to_char(encoding), coalesce(datcollate, ''),
		       CASE WHEN has_database_privilege(oid, 'CONNECT') THEN coalesce(pg_database_size(oid), 0) ELSE 0 END
		FROM pg_database
		WHERE datallowconn AND NOT datistemplate AND datname <> $1
		ORDER BY datname`, func(rows pgx.Rows) error {
		var db engine.Database
		if err := rows.Scan(&db.Name, &db.Charset, &db.Collation, &db.Size); err != nil {
			return err
		}
		databases = append(databases, db)
		return nil
	}, serverDatabase)
	if err != nil {
		return nil, fmt.Errorf("postgresql: listing databases: %w", err)
	}
	return databases, nil
}

// CreateDatabase makes the database with the server's defaults. Encoding
// and locale are the server's: a database copied from another server takes
// the destination's, which its own locales are made for, and a notice says
// where that differs from db's.
func (s *session) CreateDatabase(ctx context.Context, db engine.Database) ([]engine.Notice, error) {
	if db.Name == "" {
		return nil, errors.New("postgresql: a database to create needs a name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.conn.Exec(ctx, "CREATE DATABASE "+quoteIdent(db.Name)); err != nil {
		return nil, fmt.Errorf("postgresql: creating database %s: %w", db.Name, err)
	}
	var charset, collation string
	err := s.conn.QueryRow(ctx,
		`SELECT pg_encoding_to_char(encoding), coalesce(datcollate, '') FROM pg_database WHERE datname = $1`,
		db.Name).Scan(&charset, &collation)
	if err != nil {
		return nil, fmt.Errorf("postgresql: reading what database %s was made with: %w", db.Name, err)
	}
	var notices []engine.Notice
	if db.Charset != "" && db.Charset != charset {
		notices = append(notices, engine.Notice{
			Code: engine.NoticeCharsetNotKept, Subject: db.Name,
			Text: fmt.Sprintf("database %s was made with the server's encoding %s, not %s", db.Name, charset, db.Charset),
		})
	}
	if db.Collation != "" && db.Collation != collation {
		notices = append(notices, engine.Notice{
			Code: engine.NoticeCollationNotKept, Subject: db.Name,
			Text: fmt.Sprintf("database %s was made with the server's collation %s, not %s", db.Name, collation, db.Collation),
		})
	}
	return notices, nil
}

// DropDatabase drops the database. The server refuses while anyone else is
// connected to it, and siphon does not put them out.
func (s *session) DropDatabase(ctx context.Context, name string) error {
	if name == "" || name == serverDatabase || name == "template0" || name == "template1" {
		return fmt.Errorf("postgresql: %q is not a database to drop", name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.conn.Exec(ctx, "DROP DATABASE "+quoteIdent(name)); err != nil {
		return fmt.Errorf("postgresql: dropping database %s: %w", name, err)
	}
	return nil
}

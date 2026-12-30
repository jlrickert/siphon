package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

// fileLink is a link to a database file, as the direct connector makes
// one.
type fileLink struct{ path string }

func (l fileLink) Dial(context.Context) (net.Conn, error) { return nil, engine.ErrUnsupported }
func (l fileLink) Login() engine.Login                    { return engine.Login{} }
func (l fileLink) Tools() engine.ToolAccess               { return engine.ToolAccess{Path: l.path} }
func (l fileLink) Diagnostic() string                     { return "" }
func (l fileLink) Close() error                           { return nil }

const schema = `
CREATE TABLE customers (id INTEGER PRIMARY KEY AUTOINCREMENT, email TEXT NOT NULL UNIQUE, created_at DATETIME);
CREATE TABLE items (order_id INTEGER, line INTEGER, note TEXT, PRIMARY KEY (line, order_id));
CREATE INDEX ix_items_note ON items (note);
CREATE VIEW emails AS SELECT email FROM customers;
CREATE TRIGGER trg_items AFTER INSERT ON items BEGIN UPDATE customers SET email = email WHERE id = NEW.order_id; END;
INSERT INTO customers (email, created_at) VALUES ('a@example.com', '2025-12-01 10:00:00'), ('b@example.com', NULL);
INSERT INTO items VALUES (1, 1, 'x'), (1, 2, NULL);
DELETE FROM customers WHERE id = 2;
`

// seeded makes a database file holding schema and returns its path.
func seeded(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shop.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec(schema)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	return path
}

func open(t *testing.T, path string) engine.Session {
	t.Helper()
	s, err := New().Open(context.Background(), fileLink{path: path}, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, err := New().Open(ctx, fileLink{}, "")
	require.ErrorContains(t, err, "no database file")

	// A missing file is made, empty.
	path := filepath.Join(t.TempDir(), "new.db")
	s := open(t, path)
	_, err = os.Stat(path)
	require.NoError(t, err)
	inv, err := s.Inventory(ctx, engine.InventoryOptions{})
	require.NoError(t, err)
	require.Empty(t, inv.Tables)

	version, err := s.Version(ctx)
	require.NoError(t, err)
	require.Regexp(t, `^3\.\d+\.\d+$`, version)

	// A file that is not a database does not open.
	junk := filepath.Join(t.TempDir(), "junk.db")
	require.NoError(t, os.WriteFile(junk, []byte("this is not a database, not even close to one, and long enough to tell"), 0o600))
	_, err = New().Open(ctx, fileLink{path: junk}, "")
	require.ErrorContains(t, err, junk)

	// A path with characters a URI gives meaning to is still the path.
	odd := filepath.Join(t.TempDir(), "a?b#c%d.db")
	open(t, odd)
	_, err = os.Stat(odd)
	require.NoError(t, err)
}

func TestInventory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	inv, err := open(t, seeded(t)).Inventory(ctx, engine.InventoryOptions{Sizes: true})
	require.NoError(t, err)

	require.Len(t, inv.Tables, 2, "sqlite_sequence is SQLite's own")
	customers, items := inv.Tables[0], inv.Tables[1]
	require.Equal(t, "customers", customers.Name)
	require.Empty(t, customers.Schema)
	require.EqualValues(t, 1, customers.Rows)
	require.Positive(t, customers.Bytes, "the pages it takes, from dbstat")
	require.Equal(t, []string{"id"}, customers.PrimaryKey)
	require.Equal(t, []engine.Column{{Name: "id", Type: "INTEGER"}, {Name: "email", Type: "TEXT"}, {Name: "created_at", Type: "DATETIME"}}, customers.Columns)
	require.Equal(t, "items", items.Name)
	require.EqualValues(t, 2, items.Rows)
	require.Equal(t, []string{"line", "order_id"}, items.PrimaryKey, "in key order, not column order")

	require.Equal(t, []engine.Object{{Name: "emails"}}, inv.Views)
	require.Equal(t, []engine.Trigger{{Object: engine.Object{Name: "trg_items"}, Table: engine.Object{Name: "items"}}}, inv.Triggers)
	require.Empty(t, inv.Routines)
	require.Empty(t, inv.Events)

	// Counting reads every row, so it is done only when asked for.
	plain, err := open(t, seeded(t)).Inventory(ctx, engine.InventoryOptions{})
	require.NoError(t, err)
	require.Equal(t, customers.Columns, plain.Tables[0].Columns)
	require.Zero(t, plain.Tables[0].Rows)
	require.Zero(t, plain.Tables[0].Bytes)
}

func TestFacts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	facts, err := open(t, seeded(t)).Facts(ctx, engine.Spec{})
	require.NoError(t, err)
	require.Equal(t, Facts{
		Indexed:   map[string]bool{"items": true},
		Sequenced: map[string]bool{"customers": true},
		Triggered: map[string]bool{"items": true},
		Virtual:   map[string]bool{},
	}, facts)

	// A file without AUTOINCREMENT has no sqlite_sequence to read.
	empty := open(t, filepath.Join(t.TempDir(), "empty.db"))
	facts, err = empty.Facts(ctx, engine.Spec{})
	require.NoError(t, err)
	require.Empty(t, facts.(Facts).Sequenced)
}

func TestQuery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, seeded(t))

	all, err := s.Query(ctx, "SELECT id, email, created_at FROM customers", engine.QueryOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"id", "email", "created_at"}, all.Columns)
	require.Equal(t, [][]string{{"1", "a@example.com", "2025-12-01 10:00:00"}}, all.Rows)

	values, err := s.Query(ctx, "SELECT x'6869', NULL, 1.5, 2, 'text'", engine.QueryOptions{})
	require.NoError(t, err)
	require.Equal(t, [][]string{{"hi", engine.NullText, "1.5", "2", "text"}}, values.Rows)

	some, err := s.Query(ctx, "SELECT line FROM items ORDER BY line", engine.QueryOptions{MaxRows: 1})
	require.NoError(t, err)
	require.Len(t, some.Rows, 1)
	require.True(t, some.Truncated)

	none, err := s.Query(ctx, "SELECT line FROM items WHERE line > 9", engine.QueryOptions{})
	require.NoError(t, err)
	require.NotNil(t, none.Rows)
	require.Empty(t, none.Rows)

	written, err := s.Query(ctx, "UPDATE items SET note = 'y'", engine.QueryOptions{Write: true})
	require.NoError(t, err)
	require.EqualValues(t, 2, written.Affected)

	_, err = s.Query(ctx, "SELECT nope FROM items", engine.QueryOptions{})
	require.ErrorContains(t, err, "no such column")

	// One statement at a time, by SQLite's rule for where one ends.
	_, err = s.Query(ctx, "SELECT 1; DELETE FROM items", engine.QueryOptions{Write: true})
	require.ErrorContains(t, err, "one statement at a time")
	count, err := s.Query(ctx, "SELECT count(*) FROM items;", engine.QueryOptions{})
	require.NoError(t, err)
	require.Equal(t, "2", count.Rows[0][0])
	_, err = s.Query(ctx, "-- nothing", engine.QueryOptions{})
	require.ErrorContains(t, err, "no statement")
	_, err = s.Query(ctx, "CREATE TRIGGER t2 AFTER DELETE ON items BEGIN SELECT 1; SELECT 2; END;", engine.QueryOptions{Write: true})
	require.NoError(t, err, "a trigger's body holds semicolons")
}

func TestQuery_ReadOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := seeded(t)
	s := open(t, path)
	readOnly := engine.QueryOptions{ReadOnly: true}

	rows, err := s.Query(ctx, "SELECT email FROM customers", readOnly)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"a@example.com"}}, rows.Rows)

	// What is left of a large result is not read.
	started := time.Now()
	rows, err = s.Query(ctx, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT i FROM n",
		engine.QueryOptions{ReadOnly: true, MaxRows: 2})
	require.NoError(t, err)
	require.Equal(t, [][]string{{"1"}, {"2"}}, rows.Rows)
	require.True(t, rows.Truncated)
	require.Less(t, time.Since(started), 10*time.Second)

	// The file refuses the write, however the statement is dressed.
	for _, statement := range []string{
		"DELETE FROM items",
		"WITH x AS (SELECT 1) DELETE FROM items",
		"UPDATE items SET note = 'z' RETURNING line",
		"CREATE TABLE more (id INTEGER)",
	} {
		_, err := s.Query(ctx, statement, readOnly)
		require.Error(t, err, statement)
		_, err = s.Query(ctx, statement, engine.QueryOptions{ReadOnly: true, Write: true})
		require.Error(t, err, statement)
	}
	count, err := s.Query(ctx, "SELECT count(*) FROM items", readOnly)
	require.NoError(t, err)
	require.Equal(t, "2", count.Rows[0][0])

	// Nor can it reach another file: ATTACH is refused.
	other := filepath.Join(t.TempDir(), "other.db")
	_, err = s.Query(ctx, "ATTACH DATABASE '"+other+"' AS other", readOnly)
	require.Error(t, err)
	_, statErr := os.Stat(other)
	require.True(t, errors.Is(statErr, os.ErrNotExist), "ATTACH made a file")
	_, err = s.Query(ctx, "ATTACH DATABASE '"+path+"' AS again", readOnly)
	require.Error(t, err, "not even to read")
	// Nor write one by VACUUM INTO, which works on a read-only file.
	copied := filepath.Join(t.TempDir(), "copy.db")
	_, err = s.Query(ctx, "VACUUM INTO '"+copied+"'", readOnly)
	require.Error(t, err)
	_, statErr = os.Stat(copied)
	require.True(t, errors.Is(statErr, os.ErrNotExist), "VACUUM INTO made a file")

	// A read-only query never makes a missing file.
	missing := filepath.Join(t.TempDir(), "missing.db")
	m := open(t, missing)
	require.NoError(t, os.Remove(missing))
	_, err = m.Query(ctx, "SELECT 1", readOnly)
	require.Error(t, err)
	_, statErr = os.Stat(missing)
	require.True(t, errors.Is(statErr, os.ErrNotExist))

	// The session's own connections can still write.
	_, err = s.Query(ctx, "DELETE FROM items", engine.QueryOptions{Write: true})
	require.NoError(t, err)
}

func TestNoServer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := open(t, seeded(t))
	_, err := s.Databases(ctx)
	require.ErrorIs(t, err, engine.ErrUnsupported)
	require.ErrorIs(t, s.DropDatabase(ctx, "x"), engine.ErrUnsupported)
	_, err = s.CreateDatabase(ctx, engine.Database{Name: "x"})
	require.ErrorIs(t, err, engine.ErrUnsupported)
}

func TestCountStatements(t *testing.T) {
	t.Parallel()
	for sql, want := range map[string]int{
		"":                                    0,
		"  ;  ; ":                             0,
		"-- only a comment":                   0,
		"/* a comment */":                     0,
		"SELECT 1":                            1,
		"SELECT 1;":                           1,
		"SELECT 1; -- trailing":               1,
		"SELECT 1;;":                          1,
		"SELECT 1; SELECT 2":                  2,
		"SELECT 1; SELECT 2;":                 2,
		"SELECT ';'":                          1,
		`SELECT "a;b" FROM [c;d], ` + "`e;f`": 1,
		"SELECT 1 -- ; not here\n":            1,
		"SELECT /* ; */ 1":                    1,
		"SELECT 'it''s; fine'":                1,
		"CREATE TRIGGER t AFTER INSERT ON x BEGIN SELECT 1; SELECT 2; END;":                          1,
		"CREATE TEMP TRIGGER t AFTER INSERT ON x BEGIN SELECT CASE WHEN 1 THEN 2 END; END; SELECT 3": 2,
		"create trigger t after insert on x begin select 1; end":                                     1,
		"EXPLAIN SELECT 1; SELECT 2":                                                                 2,
		"CREATE TABLE trigger_log (end_at TEXT); SELECT 1":                                           2,
		"SELECT 'unterminated; SELECT 2":                                                             1,
		"SELECT 1; /* unterminated":                                                                  2,
	} {
		require.Equal(t, want, countStatements(sql), sql)
	}
}

package enginekit

import (
	"context"
	"database/sql"

	"github.com/jlrickert/siphon/engine"
)

// Statements is what runs a statement: a database, a connection or a
// transaction of database/sql.
type Statements interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// RunStatement runs one statement on db as opts says, and writes each value
// it returns with text.
//
// A driver for a server reads what is left of a result when it is closed, which
// for a large table is all of it. So when a ReadOnly statement has more than
// MaxRows rows, or MaxBytes of them, abandon is called first, to end the connection: db is not to be
// used again after a Truncated result. Cancelling the context would not do: the
// driver may see that the result is closed before it sees that. A driver that
// reads nothing more needs no abandon (nil).
func RunStatement(ctx context.Context, db Statements, statement string, opts engine.QueryOptions, text func(any) string, abandon func()) (*engine.QueryResult, error) {
	if opts.Write {
		done, err := db.ExecContext(ctx, statement)
		if err != nil {
			return nil, err
		}
		result := &engine.QueryResult{}
		if affected, err := done.RowsAffected(); err == nil {
			result.Affected = affected
		}
		return result, nil
	}

	rows, err := db.QueryContext(ctx, statement)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	result := &engine.QueryResult{Columns: columns, Rows: [][]string{}}
	values := make([]any, len(columns))
	targets := make([]any, len(columns))
	for i := range values {
		targets[i] = &values[i]
	}
	bytes := 0
	for rows.Next() {
		full := opts.MaxRows > 0 && len(result.Rows) == opts.MaxRows
		if !full {
			if err := rows.Scan(targets...); err != nil {
				return nil, err
			}
			row := make([]string, len(values))
			for i, value := range values {
				row[i] = text(value)
				bytes += len(row[i])
			}
			if full = opts.MaxBytes > 0 && bytes > opts.MaxBytes; !full {
				result.Rows = append(result.Rows, row)
			}
		}
		if full {
			result.Truncated = true
			if opts.ReadOnly && abandon != nil {
				abandon()
				return result, nil
			}
			break
		}
	}
	// Closing reads the rest, and an error in it is the statement's.
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return result, rows.Err()
}

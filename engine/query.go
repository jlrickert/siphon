package engine

import (
	"context"
	"fmt"
	"time"
)

// NullText is how a NULL value is written in a QueryResult.
const NullText = "NULL"

// QueryOptions says how a statement is run.
type QueryOptions struct {
	// ReadOnly has the server refuse anything that writes. It rests on the
	// server (a READ ONLY transaction, a file opened read-only), never on a
	// reading of the statement.
	ReadOnly bool
	// Write runs the statement for its effect, not its rows; the result then
	// carries how many rows it affected.
	Write bool
	// MaxRows is how many rows are returned at most; zero is all of them.
	// The rest of a ReadOnly statement's are not read from the server, at
	// the cost of its connection. Other statements run to their end.
	MaxRows int
	// MaxBytes is how much text of rows is returned at most; zero is all of it.
	// The first row that does not fit any more is left out with those after
	// it, as past MaxRows.
	MaxBytes int
	// Timeout is how long the server lets the statement run, where it can keep
	// time itself; zero leaves that to the server's own settings. It stops a
	// statement that nobody waits for any more, which the end of a context does
	// not do everywhere.
	Timeout time.Duration
}

// QueryResult is what a statement returned, every value as text and NULL as
// NullText.
type QueryResult struct {
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
	// Truncated: there were more rows than MaxRows.
	Truncated bool `json:"truncated,omitempty"`
	// Affected is how many rows a statement that writes changed.
	Affected int64 `json:"affected,omitempty"`
}

// ExecuteOptions says how Executor.Execute runs its statements. Each field is
// as in QueryOptions, and holds for every statement by itself.
type ExecuteOptions struct {
	MaxRows  int
	MaxBytes int
	Timeout  time.Duration
}

// Query are the options of one of the statements.
func (o ExecuteOptions) Query() QueryOptions {
	return QueryOptions{MaxRows: o.MaxRows, MaxBytes: o.MaxBytes, Timeout: o.Timeout}
}

// Executor is a Session that runs several statements as one.
type Executor interface {
	// Execute runs the statements in their order, in one transaction: when one
	// fails, those before it are undone and those after it are not run. What it
	// returns is a *StatementError then. One statement alone is not put in a
	// transaction, which some refuse to run in.
	//
	// A statement that begins or ends a transaction itself is refused when there
	// are several. A server that commits by itself at some (MariaDB, when a
	// table is changed) does so here too.
	Execute(ctx context.Context, statements []string, opts ExecuteOptions) ([]QueryResult, error)
}

// StatementError is why the statements given to an Executor did not run.
type StatementError struct {
	// Statement is the one that failed, counted from 1; one more than there are
	// when it was committing them.
	Statement int
	// Kept is set when statements before it may have been committed already.
	Kept bool
	Err  error
}

func (e *StatementError) Error() string { return fmt.Sprintf("statement %d: %v", e.Statement, e.Err) }

func (e *StatementError) Unwrap() error { return e.Err }

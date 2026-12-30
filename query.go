package siphon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/scope"
	"github.com/jlrickert/siphon/internal/sqlclass"
)

// QueryRequest is one statement to run.
type QueryRequest struct {
	// On is where it runs: a database, or a server without one.
	On engine.Target
	// SQL is a single statement. Several in one call are refused by the
	// engine.
	SQL string
	// ReadOnly has the server refuse anything that writes. A target whose
	// policy is read-only is always queried this way.
	ReadOnly bool
	// MaxRows is how many rows are returned at most (engine.QueryOptions).
	// Zero is all of them.
	MaxRows int
	// MaxBytes and Timeout are as in engine.QueryOptions.
	MaxBytes int
	Timeout  time.Duration
}

// QueryResult is what a statement returned.
type QueryResult struct {
	On string
	// ReadOnly reports whether the statement ran where it could not write.
	ReadOnly bool
	engine.QueryResult
	Elapsed time.Duration
}

// Query runs one statement and returns its rows as text.
//
// Read-only is the engine's doing: the statement runs in a transaction or on
// a connection that cannot write, and one that could leave it is refused with
// an error wrapping ErrReadOnly. A statement that plainly writes is also
// turned away before connecting, which only saves the connection.
func (c *Client) Query(ctx context.Context, req QueryRequest) (*QueryResult, error) {
	result, err := c.query(ctx, req)
	return result, opError("query", req.On, err)
}

func (c *Client) query(ctx context.Context, req QueryRequest) (*QueryResult, error) {
	start := c.rt.Clock().Now()
	statement := strings.TrimSpace(req.SQL)
	if statement == "" {
		return nil, fmt.Errorf("%w: no SQL given", ErrInvalidRequest)
	}
	if err := checkLimits(req.MaxRows, req.MaxBytes, req.Timeout); err != nil {
		return nil, err
	}
	t, e, err := c.prepareSource(req.On)
	if err != nil {
		return nil, err
	}
	readOnly := req.ReadOnly || t.Policy.ReadOnly
	writes := sqlclass.IsWriteQuery(statement)
	if readOnly && writes {
		return nil, fmt.Errorf("%w: %s is queried read-only, and the statement writes", ErrReadOnly, t.Label())
	}

	sc := &scope.Scope{}
	defer func() { _ = sc.Close() }()
	session, _, err := c.open(ctx, sc, e, t, engine.Need{Database: t.Database})
	if err != nil {
		return nil, err
	}
	rows, err := session.Query(ctx, statement, engine.QueryOptions{ReadOnly: readOnly, Write: writes, MaxRows: req.MaxRows,
		MaxBytes: req.MaxBytes, Timeout: req.Timeout})
	if err != nil {
		return nil, err
	}
	return &QueryResult{On: t.Label(), ReadOnly: readOnly, QueryResult: *rows, Elapsed: c.rt.Clock().Now().Sub(start)}, nil
}

func checkLimits(rows, bytes int, timeout time.Duration) error {
	switch {
	case rows < 0:
		return fmt.Errorf("%w: max rows must not be negative", ErrInvalidRequest)
	case bytes < 0:
		return fmt.Errorf("%w: max bytes must not be negative", ErrInvalidRequest)
	case timeout < 0:
		return fmt.Errorf("%w: the timeout must not be negative", ErrInvalidRequest)
	}
	return nil
}

// ExecuteRequest is statements to run as one.
type ExecuteRequest struct {
	// On is where they run: a database, or a server without one.
	On engine.Target
	// Statements are the statements, one in each.
	Statements []string
	engine.ExecuteOptions
}

// ExecuteResult is what the statements returned, one result each.
type ExecuteResult struct {
	On      string
	Results []engine.QueryResult
	Elapsed time.Duration
}

// StatementError is the error of Execute when one of the statements failed.
type StatementError = engine.StatementError

// Execute runs statements in one transaction (engine.Executor): all of them, or
// when one fails none, as far as the server can undo them. A read-only target
// is ErrReadOnly, whatever they do.
func (c *Client) Execute(ctx context.Context, req ExecuteRequest) (*ExecuteResult, error) {
	result, err := c.execute(ctx, req)
	return result, opError("execute", req.On, err)
}

func (c *Client) execute(ctx context.Context, req ExecuteRequest) (*ExecuteResult, error) {
	start := c.rt.Clock().Now()
	if err := checkLimits(req.MaxRows, req.MaxBytes, req.Timeout); err != nil {
		return nil, err
	}
	statements := make([]string, len(req.Statements))
	for i, s := range req.Statements {
		if statements[i] = strings.TrimSpace(s); statements[i] == "" {
			return nil, fmt.Errorf("%w: statement %d is empty", ErrInvalidRequest, i+1)
		}
		if word := sqlclass.Keyword(s); len(req.Statements) > 1 && sqlclass.Transaction(word) {
			return nil, fmt.Errorf("%w: statement %d: %s has no place here: the statements run in one transaction already", ErrInvalidRequest, i+1, word)
		}
	}
	if len(statements) == 0 {
		return nil, fmt.Errorf("%w: no SQL given", ErrInvalidRequest)
	}
	t, e, err := c.prepareSource(req.On)
	if err != nil {
		return nil, err
	}
	if t.Policy.ReadOnly {
		return nil, fmt.Errorf("%w: %s", ErrReadOnly, t.Label())
	}
	sc := &scope.Scope{}
	defer func() { _ = sc.Close() }()
	session, _, err := c.open(ctx, sc, e, t, engine.Need{Database: t.Database})
	if err != nil {
		return nil, err
	}
	executor, ok := session.(engine.Executor)
	if !ok {
		return nil, fmt.Errorf("%w: several statements as one", engine.ErrUnsupported)
	}
	results, err := executor.Execute(ctx, statements, req.ExecuteOptions)
	if err != nil {
		return nil, err
	}
	return &ExecuteResult{On: t.Label(), Results: results, Elapsed: c.rt.Clock().Now().Sub(start)}, nil
}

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
	// MaxRows stops reading after this many rows. Zero reads them all.
	MaxRows int
}

// QueryResult is what a statement returned.
type QueryResult struct {
	On string `json:"on"`
	// ReadOnly reports whether the statement ran where it could not write.
	ReadOnly bool `json:"read_only"`
	engine.QueryResult
	Elapsed time.Duration `json:"elapsed"`
}

// Query runs one statement and returns its rows as text.
//
// Read-only is the server's doing: the statement runs in a transaction or
// on a connection that cannot write, so it does not matter what the
// statement is dressed as. A statement that plainly writes is also turned
// away before connecting, with an error wrapping ErrReadOnly, which only
// saves the connection.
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
	if req.MaxRows < 0 {
		return nil, fmt.Errorf("%w: max rows must not be negative", ErrInvalidRequest)
	}
	t, e, err := c.prepareTarget(req.On)
	if err != nil {
		return nil, err
	}
	readOnly := req.ReadOnly || t.Policy.ReadOnly
	writes := sqlclass.IsWriteQuery(statement)
	if readOnly && writes {
		return nil, fmt.Errorf("%w: %s is queried read-only, and the statement writes", ErrReadOnly, t.Label())
	}

	sc := scope.New(c.rt)
	defer func() { _ = sc.Close() }()
	session, _, err := c.open(ctx, sc, e, t, engine.Need{Database: t.Database, Purpose: "run SQL on " + t.Label()})
	if err != nil {
		return nil, err
	}
	rows, err := session.Query(ctx, statement, engine.QueryOptions{ReadOnly: readOnly, Write: writes, MaxRows: req.MaxRows})
	if err != nil {
		return nil, err
	}
	return &QueryResult{On: t.Label(), ReadOnly: readOnly, QueryResult: *rows, Elapsed: c.rt.Clock().Now().Sub(start)}, nil
}

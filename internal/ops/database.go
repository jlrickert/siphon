package ops

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/pool"
)

// PingRequest tests connections.
type PingRequest struct {
	// Targets are references; none is the default connection.
	Targets []string `json:"targets,omitempty" flag:"-" jsonschema:"connections to test: NAME, NAME:DATABASE or a URL; none is the default connection"`
	All     bool     `json:"all,omitempty" jsonschema:"test every configured connection"`
	Reach
}

// PingResult is how each connection tested went, in the order asked for.
type PingResult struct {
	Connections []PingOutcome `json:"connections"`
}

// PingOutcome is one connection tested.
type PingOutcome struct {
	// Ref is the reference as given.
	Ref     string      `json:"ref"`
	Target  string      `json:"target"`
	OK      bool        `json:"ok"`
	Engine  engine.Kind `json:"engine,omitempty"`
	Version string      `json:"version,omitempty"`
	Elapsed Duration    `json:"elapsed"`
	// Via is the SSH host it was reached through.
	Via   string `json:"via,omitempty"`
	Error *Error `json:"error,omitempty"`
}

// pingsAtOnce is how many connections are tested at once.
const pingsAtOnce = 8

// Ping connects to each target and reports its server's version. When any
// fails the result says which, and the error is ErrSomeFailed.
func (o *Ops) Ping(ctx context.Context, req PingRequest) (_ *PingResult, err error) {
	defer classify(OpPing, &err)
	c, err := o.begin()
	if err != nil {
		return nil, err
	}
	refs := req.Targets
	switch {
	case req.All && len(refs) > 0:
		return nil, fmt.Errorf("%w: all takes no connections", errInvalid)
	case req.All:
		refs = c.resolver.Names()
	case len(refs) == 0:
		refs = []string{""}
	}
	result := &PingResult{Connections: make([]PingOutcome, len(refs))}
	order := make([]int, len(refs))
	for i := range refs {
		order[i] = i
	}
	// Only one ssh at a time may ask the person at the terminal.
	var terminal sync.Mutex
	pool.Run(context.WithoutCancel(ctx), pingsAtOnce, order, false, func(_ context.Context, i int) error {
		result.Connections[i] = c.ping(ctx, refs[i], req.Reach, &terminal)
		return nil
	}, nil)
	failed := 0
	for _, outcome := range result.Connections {
		if !outcome.OK {
			failed++
		}
	}
	if failed > 0 {
		return result, fmt.Errorf("%w: %d of %d", ErrSomeFailed, failed, len(refs))
	}
	return result, nil
}

func (c *call) ping(ctx context.Context, ref string, reach Reach, terminal *sync.Mutex) PingOutcome {
	out := PingOutcome{Ref: ref, Target: ref}
	t, err := c.resolve(ref, reach)
	if err == nil {
		out.Target = t.Label()
		if c.o.opts.Interactive && !t.Via.IsZero() {
			terminal.Lock()
			defer terminal.Unlock()
		}
		var p *siphon.PingResult
		if p, err = c.client.Ping(ctx, t); err == nil {
			out.OK, out.Engine, out.Version, out.Elapsed, out.Via = true, p.Engine, p.Version, Duration(p.Elapsed), p.Via
		}
	}
	if err != nil {
		out.Error = newError(OpPing, err)
	}
	return out
}

// InspectRequest lists what a database holds, or a server's databases.
type InspectRequest struct {
	Target string `json:"target,omitempty" flag:"-" jsonschema:"the database or server: NAME, NAME:DATABASE or a URL; empty is the default connection"`
	Reach
}

// InspectResult is what a database holds, or which databases a server holds.
type InspectResult = siphon.Inspection

// Inspect lists what a database holds, or, for a server, its databases.
func (o *Ops) Inspect(ctx context.Context, req InspectRequest) (_ *InspectResult, err error) {
	defer classify(OpInspect, &err)
	c, err := o.begin()
	if err != nil {
		return nil, err
	}
	t, err := c.resolve(req.Target, req.Reach)
	if err != nil {
		return nil, err
	}
	return c.client.Inspect(ctx, t)
}

// QueryRequest runs one SQL statement.
type QueryRequest struct {
	Target string `json:"target" flag:"-" jsonschema:"where it runs: NAME, NAME:DATABASE or a URL"`
	SQL    string `json:"sql" flag:"-" jsonschema:"one SQL statement"`
	// ReadOnly has the server refuse anything that writes. A connection
	// configured readonly always runs so.
	ReadOnly bool `json:"read_only,omitempty" jsonschema:"have the server refuse anything that writes"`
	MaxRows  int  `json:"max_rows,omitempty" jsonschema:"stop after this many rows; 0 reads them all"`
	Reach
}

// QueryResult is what a statement returned, every value as text and NULL as
// NULL.
type QueryResult struct {
	On string `json:"on"`
	// ReadOnly reports whether it ran where it could not write.
	ReadOnly  bool       `json:"read_only"`
	Columns   []string   `json:"columns"`
	Rows      [][]string `json:"rows"`
	Truncated bool       `json:"truncated,omitempty"`
	Affected  int64      `json:"affected,omitempty"`
	Elapsed   Duration   `json:"elapsed"`
}

// Query runs one statement.
func (o *Ops) Query(ctx context.Context, req QueryRequest) (_ *QueryResult, err error) {
	defer classify(OpQuery, &err)
	if req.MaxRows < 0 {
		return nil, fmt.Errorf("%w: max_rows must not be negative", errInvalid)
	}
	if req.SQL == "" {
		return nil, fmt.Errorf("%w: no statement given", errInvalid)
	}
	c, err := o.begin()
	if err != nil {
		return nil, err
	}
	t, err := c.resolve(req.Target, req.Reach)
	if err != nil {
		return nil, err
	}
	r, err := c.client.Query(ctx, siphon.QueryRequest{On: t, SQL: req.SQL, ReadOnly: req.ReadOnly, MaxRows: req.MaxRows})
	if err != nil {
		return nil, err
	}
	return &QueryResult{
		On: r.On, ReadOnly: r.ReadOnly, Columns: r.Columns, Rows: r.Rows,
		Truncated: r.Truncated, Affected: r.Affected, Elapsed: Duration(r.Elapsed),
	}, nil
}

// ErrSomeFailed: some of the connections tested failed.
var ErrSomeFailed = errors.New("connections failed")

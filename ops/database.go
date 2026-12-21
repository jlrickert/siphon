package ops

import (
	"context"
	"fmt"
	"io"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/format"
)

// The names of the operations, as their envelopes give them.
const (
	OpPing          = "ping"
	OpInspect       = "inspect"
	OpQuery         = "query"
	OpTransfer      = "transfer"
	OpBackup        = "backup"
	OpBackupList    = "backup-list"
	OpBackupVerify  = "backup-verify"
	OpBackupExtract = "backup-extract"
	OpRestore       = "restore"
	OpConnList      = "conn-list"
	OpConnAdd       = "conn-add"
	OpConnRemove    = "conn-remove"
	OpConfigShow    = "config-show"
	OpConfigEdit    = "config-edit"
	OpSecretSet     = "secret-set"
	OpSecretRemove  = "secret-remove"
	OpSecretList    = "secret-list"
	OpAgentStatus   = "agent-status"
	OpAgentUnlock   = "agent-unlock"
	OpAgentLock     = "agent-lock"
	OpAgentStop     = "agent-stop"
	OpAgentRun      = "agent-run"
)

// Reach adjusts how a reference is reached. It is for a URL, which has
// nowhere else to say it, and overrides a connection's own values.
type Reach struct {
	SSH         string `json:"ssh,omitempty" yaml:"-" jsonschema:"reach it through this SSH host: [user@]host[:port]"`
	PasswordEnv string `json:"password_env,omitempty" yaml:"-" jsonschema:"the environment variable that holds the password"`
}

// PingRequest tests connections.
type PingRequest struct {
	// Targets are references; none is the default connection.
	Targets []string `json:"targets,omitempty" yaml:"-" flag:"-" jsonschema:"connections to test: NAME, NAME:DATABASE or a URL; none is the default connection"`
	All     bool     `json:"all,omitempty" yaml:"-" jsonschema:"test every configured connection"`
	Reach
}

// PingResult is how each connection tested went.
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

// Ping connects to each target and reports its server's version. When any
// fails the result says which, and the error is ErrSomeFailed.
func (o *Ops) Ping(ctx context.Context, inv Invocation, req PingRequest) (*PingResult, error) {
	result, err := o.ping(ctx, inv, req)
	return result, wrap(OpPing, err)
}

func (o *Ops) ping(ctx context.Context, inv Invocation, req PingRequest) (*PingResult, error) {
	c, err := o.begin(inv)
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
	client, err := c.client()
	if err != nil {
		return nil, err
	}
	result := &PingResult{Connections: []PingOutcome{}}
	failed := 0
	for _, ref := range refs {
		out := PingOutcome{Ref: ref, Target: ref}
		t, err := c.resolve(ref, req.SSH, req.PasswordEnv)
		if err == nil {
			out.Target = t.Label()
			var p *siphon.PingResult
			if p, err = client.Ping(ctx, t); err == nil {
				out.OK, out.Engine, out.Version, out.Elapsed, out.Via = true, p.Engine, p.Version, Duration(p.Elapsed), p.Via
			}
		}
		if err != nil {
			failed++
			out.Error = wrap(OpPing, err).(*Error)
		}
		result.Connections = append(result.Connections, out)
	}
	if failed > 0 {
		return result, fmt.Errorf("%w: %d of %d", ErrSomeFailed, failed, len(refs))
	}
	return result, nil
}

// InspectRequest lists what a database holds, or a server's databases.
type InspectRequest struct {
	Target string `json:"target,omitempty" yaml:"-" flag:"-" jsonschema:"the database or server: NAME, NAME:DATABASE or a URL; empty is the default connection"`
	Reach
}

// InspectResult is what a database holds, or which databases a server
// holds.
type InspectResult = siphon.Inspection

// Inspect lists what a database holds, or, for a server, its databases.
func (o *Ops) Inspect(ctx context.Context, inv Invocation, req InspectRequest) (*InspectResult, error) {
	result, err := o.inspect(ctx, inv, req)
	return result, wrap(OpInspect, err)
}

func (o *Ops) inspect(ctx context.Context, inv Invocation, req InspectRequest) (*InspectResult, error) {
	c, err := o.begin(inv)
	if err != nil {
		return nil, err
	}
	t, err := c.resolve(req.Target, req.SSH, req.PasswordEnv)
	if err != nil {
		return nil, err
	}
	client, err := c.client()
	if err != nil {
		return nil, err
	}
	return client.Inspect(ctx, t)
}

// QueryRequest runs one SQL statement.
type QueryRequest struct {
	Target string `json:"target" yaml:"-" flag:"-" jsonschema:"where it runs: NAME, NAME:DATABASE or a URL"`
	SQL    string `json:"sql" yaml:"-" flag:"-" jsonschema:"one SQL statement"`
	// ReadOnly has the server refuse anything that writes. A call that may
	// not write, and a connection configured readonly, always run so.
	ReadOnly bool `json:"read_only,omitempty" yaml:"-" jsonschema:"have the server refuse anything that writes"`
	MaxRows  int  `json:"max_rows,omitempty" yaml:"-" jsonschema:"stop after this many rows; 0 reads them all"`
	Reach
}

// QueryResult is what a statement returned, every value as text and NULL
// as NULL.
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

// Query runs one statement. It is read-only unless the call may write and
// the request does not ask for read-only; read-only is the server's doing.
func (o *Ops) Query(ctx context.Context, inv Invocation, req QueryRequest) (*QueryResult, error) {
	result, err := o.query(ctx, inv, req)
	return result, wrap(OpQuery, err)
}

func (o *Ops) query(ctx context.Context, inv Invocation, req QueryRequest) (*QueryResult, error) {
	if req.MaxRows < 0 {
		return nil, fmt.Errorf("%w: max_rows must not be negative", errInvalid)
	}
	c, err := o.begin(inv)
	if err != nil {
		return nil, err
	}
	t, err := c.resolve(req.Target, req.SSH, req.PasswordEnv)
	if err != nil {
		return nil, err
	}
	client, err := c.client()
	if err != nil {
		return nil, err
	}
	r, err := client.Query(ctx, siphon.QueryRequest{On: t, SQL: req.SQL, ReadOnly: req.ReadOnly || !inv.AllowWrites, MaxRows: req.MaxRows})
	if err != nil {
		return nil, err
	}
	return &QueryResult{
		On: r.On, ReadOnly: r.ReadOnly, Columns: r.Columns, Rows: r.Rows,
		Truncated: r.Truncated, Affected: r.Affected, Elapsed: Duration(r.Elapsed),
	}, nil
}

// QueryFormats are the forms WriteRows writes a result's rows in.
func QueryFormats() []string { return []string{"table", "csv", "json"} }

// WriteRows writes the result's rows to w as a table, CSV or JSON (its
// columns and rows); the empty format is a table.
func (r *QueryResult) WriteRows(w io.Writer, form string) error {
	f, err := format.NewFormatter(format.OutputFormat(form))
	if err != nil {
		return fmt.Errorf("%w: %w", errInvalid, err)
	}
	return f.Format(w, &engine.QueryResult{Columns: r.Columns, Rows: r.Rows, Truncated: r.Truncated, Affected: r.Affected})
}

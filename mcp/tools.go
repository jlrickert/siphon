package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/ops"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The tools' names.
const (
	ToolConnections  = "connections"
	ToolConnTest     = "conn_test"
	ToolInspect      = "inspect"
	ToolQuery        = "query"
	ToolTransfer     = "transfer"
	ToolBackupCreate = "backup_create"
	ToolBackupList   = "backup_list"
	ToolBackupVerify = "backup_verify"
	ToolRestore      = "restore"
)

// The keys of a request no tool takes, and why: an endpoint is reached
// only as the configuration says.
const (
	whySSH         = "an SSH host is the configuration's to give"
	whyPasswordEnv = "a password variable is the configuration's to give"
)

// tool is one tool: its name, what it says it does, the ops request its
// input is made of, and the keys of that request it does not take.
type tool struct {
	name        string
	description string
	// in is the input's type, and request the ops request type it holds:
	// itself, or a struct it embeds.
	in, request reflect.Type
	// excluded are the request's json keys left out of the input's schema,
	// with why.
	excluded map[string]string
	// input and output are the schemas, derived from the input and result
	// types.
	input         *jsonschema.Schema
	output        any
	readOnly      bool
	destructive   bool
	add           func(*sdk.Server)
}

// Connections is what the connections tool returns: each configured
// connection by name, never where it is or who logs in.
type Connections struct {
	Connections []Connection `json:"connections"`
}

// Connection is a configured connection as a client sees it.
type Connection struct {
	Name string `json:"name"`
	// Engine is empty when the configuration does not say it.
	Engine engine.Kind `json:"engine,omitempty"`
	// Database is the connection's one database; empty for a server, whose
	// databases inspect lists, and for a file.
	Database string `json:"database,omitempty"`
	ReadOnly bool   `json:"readonly"`
}

// QueryInput is the query tool's input: the ops request, with write in
// place of read_only, as a statement here is read-only unless it asks.
type QueryInput struct {
	ops.QueryRequest
	Write bool `json:"write,omitempty" yaml:"-" jsonschema:"let the statement write; refused unless the server was started with --allow-writes, and still refused on a readonly connection"`
}

// tools are the server's tools.
func (s *server) tools() []*tool {
	reach := map[string]string{"ssh": whySSH, "password_env": whyPasswordEnv}
	return []*tool{
		newTool(s, ToolConnections, ops.OpConnList,
			"List the configured connections: name, engine, database and whether it is readonly. "+
				"Every other tool names an endpoint by one of these names, as NAME or NAME:DATABASE.",
			nil, readOnly,
			func(ctx context.Context, inv ops.Invocation, req ops.ConnListRequest) (*Connections, error) {
				list, err := s.ops.ConnList(ctx, inv, req)
				if err != nil {
					return nil, err
				}
				out := &Connections{Connections: []Connection{}}
				for _, c := range list.Connections {
					out.Connections = append(out.Connections, Connection{Name: c.Name, Engine: c.Engine, Database: c.Database, ReadOnly: c.ReadOnly})
				}
				return out, nil
			}),
		newTool(s, ToolConnTest, ops.OpPing,
			"Connect to configured connections and report each server's engine and version. "+
				"No targets tests the default connection; all tests every one. "+
				"When any fails, the error is connections-failed and the result says which.",
			reach, readOnly,
			func(ctx context.Context, inv ops.Invocation, req ops.PingRequest) (*ops.PingResult, error) {
				r, err := s.ops.Ping(ctx, inv, req)
				if r != nil {
					// Where a connection leads is the configuration's
					// business, as in the connections tool.
					for i := range r.Connections {
						r.Connections[i].Via = ""
					}
				}
				return r, err
			}),
		newTool(s, ToolInspect, ops.OpInspect,
			"List the tables, views, routines, triggers and events of a database, with row estimates, primary keys and columns; "+
				"for a connection to a server without a database, the databases on it that the connection may use.",
			reach, readOnly, s.ops.Inspect),
		newTool(s, ToolQuery, ops.OpQuery,
			fmt.Sprintf("Run one SQL statement and return its rows, at most %d unless max_rows says otherwise. ", DefaultMaxRows)+
				"It runs read-only, which the database server enforces, unless write is set; "+
				"write is refused unless the server allows writes, and a readonly connection is always read-only.",
			map[string]string{
				"read_only":    "a statement is read-only unless the call sets write",
				"ssh":          whySSH,
				"password_env": whyPasswordEnv,
			},
			func(t *tool) {
				t.readOnly = !s.opts.AllowWrites
				t.destructive = s.opts.AllowWrites
				// Here 0 is the default, not every row, as ops has it.
				t.input.Properties["max_rows"].Description = fmt.Sprintf("stop after this many rows; 0 or none is %d", DefaultMaxRows)
			},
			s.query),
		newTool(s, ToolTransfer, ops.OpTransfer,
			"Copy a database, or some of its tables and rows, into another database of the same engine, "+
				"or into a file ending in .sql, .sql.gz or .sql.zst. Each table taken is replaced in the destination, "+
				"after what it held is backed up into the backup directory (unless no_backup). "+
				"dry_run returns the plan and changes nothing"+s.writesNeeded()+".",
			map[string]string{
				"from_ssh": whySSH, "to_ssh": whySSH,
				"from_password_env": whyPasswordEnv, "to_password_env": whyPasswordEnv,
			},
			s.writer, s.ops.Transfer),
		newTool(s, ToolBackupCreate, ops.OpBackup,
			"Back up a database, or part of one, into a new directory: by name in the backup directory, or the directory dir names, which must not exist. "+
				"Always allowed: it writes nothing but that directory.",
			reach, nil, s.ops.Backup),
		newTool(s, ToolBackupList, ops.OpBackupList,
			"List the finished backups in the backup directory, or in the directory dir names, newest first.",
			nil, readOnly, s.ops.BackupList),
		newTool(s, ToolBackupVerify, ops.OpBackupVerify,
			"Check every file of a backup against the size and checksum its manifest records.",
			nil, readOnly, s.ops.BackupVerify),
		newTool(s, ToolRestore, ops.OpRestore,
			"Load a backup, or part of one, into a database of the same engine. Every file is verified before anything connects; "+
				"a database that is not empty is refused unless force. dry_run verifies the backup and returns the plan"+s.writesNeeded()+".",
			reach, s.writer, s.ops.Restore),
	}
}

// writesNeeded is what a tool that writes says when the server may not.
func (s *server) writesNeeded() string {
	if s.opts.AllowWrites {
		return ""
	}
	return "; this server allows nothing else"
}

// readOnly marks a tool that changes nothing.
func readOnly(t *tool) { t.readOnly = true }

// writer marks a tool that replaces what a database holds, when the server
// allows writes; otherwise it only plans, and changes nothing.
func (s *server) writer(t *tool) {
	t.readOnly = !s.opts.AllowWrites
	t.destructive = s.opts.AllowWrites
}

// query runs the query tool: read-only unless write, write only when the
// server allows it, and DefaultMaxRows when max_rows is not given.
func (s *server) query(ctx context.Context, inv ops.Invocation, in QueryInput) (*ops.QueryResult, error) {
	if in.Write && !s.opts.AllowWrites {
		return nil, fmt.Errorf("%w: this server only reads databases, so a query cannot set write (siphon mcp --allow-writes permits it)", ops.ErrWritesNotAllowed)
	}
	req := in.QueryRequest
	req.ReadOnly = !in.Write
	if req.MaxRows == 0 {
		req.MaxRows = DefaultMaxRows
	}
	return s.ops.Query(ctx, inv, req)
}

// newTool makes a tool whose input is In, the ops request Req or a struct
// that embeds it, and whose output is what *Out points to. run is the
// operation; its errors become failure results.
func newTool[In, Out any](s *server, name, op, description string, excluded map[string]string, mark func(*tool),
	run func(context.Context, ops.Invocation, In) (*Out, error),
) *tool {
	t := &tool{
		name: name, description: description, excluded: excluded,
		in: reflect.TypeFor[In](), request: requestType(reflect.TypeFor[In]()),
	}
	t.input = inputSchema[In](excluded)
	t.output = outputSchema[Out]()
	if mark != nil {
		mark(t)
	}
	t.add = func(srv *sdk.Server) {
		annotations := &sdk.ToolAnnotations{ReadOnlyHint: t.readOnly, DestructiveHint: &t.destructive, OpenWorldHint: new(false)}
		sdk.AddTool(srv, &sdk.Tool{
			Name: name, Description: description, InputSchema: t.input, OutputSchema: t.output, Annotations: annotations,
		}, func(ctx context.Context, req *sdk.CallToolRequest, in In) (*sdk.CallToolResult, *Out, error) {
			if r, ok := any(&in).(*ops.TransferRequest); ok {
				// A profile fills in only what the call did not give, and a
				// call gives false or 0 as surely as true.
				r.Given = argumentKeys(req)
			}
			out, err := run(ctx, s.invocation(ctx, req, name), in)
			if err != nil {
				var result any
				if out != nil {
					result = out
				}
				return failure(op, result, err), nil, nil
			}
			return nil, out, nil
		})
	}
	return t
}

// argumentKeys are the keys of a call's arguments, sorted. The server has
// read them into the input already, so they are an object.
func argumentKeys(req *sdk.CallToolRequest) []string {
	keys := []string{}
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return keys
	}
	var arguments map[string]json.RawMessage
	if err := json.Unmarshal(req.Params.Arguments, &arguments); err != nil {
		return keys
	}
	for key := range arguments {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// requestType is the ops request a tool's input holds: the input itself,
// or the ops struct it embeds.
func requestType(in reflect.Type) reflect.Type {
	if in.PkgPath() == reflect.TypeFor[ops.Options]().PkgPath() {
		return in
	}
	for i := range in.NumField() {
		f := in.Field(i)
		if f.Anonymous && f.Type.PkgPath() == reflect.TypeFor[ops.Options]().PkgPath() {
			return f.Type
		}
	}
	return in
}

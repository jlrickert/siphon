// Package mcp is siphon's Model Context Protocol server: siphon's
// operations as tools an MCP client (an AI assistant, usually) can call.
//
// A tool decides nothing an operation decides. Its input is the ops
// request of its operation, with the fields a client may not give left
// out of its schema; its output is the ops result, as structured content;
// its errors are ops' typed errors, in the envelope the command line's
// --json prints, as text only (the output schema is the result's). Each call reads the configuration again, as every ops
// call does.
//
// What a client may reach is narrower than what a person at the command
// line may:
//
//   - Endpoints are connection names only (NAME or NAME:DATABASE): no URL,
//     no SSH host and no password variable given from outside
//     (ops.Invocation.NamesOnly). The connections tool shows a
//     connection's name, engine, database and whether it is readonly,
//     never its host, user or SSH host.
//   - Without Options.AllowWrites a query is read-only and a transfer or a
//     restore must be a dry run (ops' write policy). With it, a query is
//     still read-only unless the call sets write. A backup only makes a new
//     directory and is always allowed.
//   - Nobody is at a terminal: no passphrase is asked and ssh never
//     prompts. A connection whose password is in the vault is reached
//     through the agent, which asks a person itself.
//
// The steps of a transfer, a backup or a restore, and the waits for the
// agent, are sent as progress notifications to a call that asks for them
// (a progress token).
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/jlrickert/siphon/ops"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// DefaultMaxRows is how many rows the query tool returns when max_rows
// says nothing. A client reads every row it is given; a table read whole
// would fill it.
const DefaultMaxRows = 200

// Options configure the server.
type Options struct {
	// AllowWrites lets tools write to databases: a query that sets write,
	// a transfer and a restore that are not dry runs. Without it the
	// server only reads databases (and makes backups, which write only a
	// new directory).
	AllowWrites bool
	// Version is siphon's, as the server introduces itself.
	Version string
}

// server holds what every tool call shares.
type server struct {
	ops  *ops.Ops
	opts Options
}

// NewServer returns an MCP server whose tools call o.
func NewServer(o *ops.Ops, opts Options) *sdk.Server {
	if opts.Version == "" {
		opts.Version = "dev"
	}
	s := &server{ops: o, opts: opts}
	mode := "This server only reads databases: SQL runs read-only, and transfer and restore must be given dry_run. " +
		"backup_create is always allowed: it only makes a new directory."
	if opts.AllowWrites {
		mode = "This server may write to databases: transfer and restore run when dry_run is not set. " +
			"SQL still runs read-only unless the call sets write."
	}
	srv := sdk.NewServer(&sdk.Implementation{Name: "siphon", Version: opts.Version}, &sdk.ServerOptions{
		Instructions: "Transfer, back up, restore and query MariaDB, PostgreSQL and SQLite databases. " +
			"An endpoint is the name of a configured connection (the connections tool lists them), " +
			"or NAME:DATABASE for another database on that connection's server; URLs are not accepted. " + mode,
	})
	for _, t := range s.tools() {
		t.add(srv)
	}
	return srv
}

// Serve runs the server on in and out, one JSON-RPC message a line, until
// in ends or ctx is done.
func Serve(ctx context.Context, o *ops.Ops, opts Options, in io.Reader, out io.Writer) error {
	transport := &sdk.IOTransport{Reader: io.NopCloser(in), Writer: nopCloser{out}}
	return NewServer(o, opts).Run(ctx, transport)
}

// nopCloser leaves the writer open: it is the process's standard output,
// which is not the server's to close.
type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// invocation is a tool call's: what it may write, that it names
// connections only, and where its steps and waits are reported. The
// command line the agent shows a person asked to approve a login is the
// tool and its arguments, and Via names the client.
func (s *server) invocation(ctx context.Context, req *sdk.CallToolRequest, tool string) ops.Invocation {
	inv := ops.Invocation{
		CommandLine: commandLine(tool, req),
		Via:         via(req),
		AllowWrites: s.opts.AllowWrites,
		NamesOnly:   true,
	}
	if p := newProgress(ctx, req); p != nil {
		inv.OnEvent = p.event
		inv.OnWait = p.wait
	}
	return inv
}

// commandLine writes a tool call as a person can read it: the tool and its
// arguments, which hold no password (no tool takes one).
func commandLine(tool string, req *sdk.CallToolRequest) string {
	line := "siphon mcp " + tool
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return line
	}
	var b bytes.Buffer
	if err := json.Compact(&b, req.Params.Arguments); err != nil || b.String() == "{}" || b.String() == "null" {
		return line
	}
	return line + " " + b.String()
}

// via names the client, as it introduced itself.
func via(req *sdk.CallToolRequest) string {
	const server = "through siphon mcp"
	if req == nil || req.Session == nil {
		return "an MCP client, " + server
	}
	params := req.Session.InitializeParams()
	if params == nil || params.ClientInfo == nil || params.ClientInfo.Name == "" {
		return "an MCP client, " + server
	}
	name := params.ClientInfo.Name
	if params.ClientInfo.Version != "" {
		name += " " + params.ClientInfo.Version
	}
	return fmt.Sprintf("the MCP client %q, %s", name, server)
}

// failure is the result of a call that failed: ops' envelope, the error
// with its code and whatever the operation returned before it failed (the
// connections that did answer, the steps that ran), as the text.
//
// It is not structured content. A tool's output schema is its result's,
// which the envelope does not match, and a client may check whatever
// structured content it is given against that schema, failed calls too;
// it would then report a schema mismatch instead of the error.
func failure(op string, result any, err error) *sdk.CallToolResult {
	env := ops.NewEnvelope(op, result, err)
	data, merr := json.Marshal(env)
	if merr != nil {
		env = ops.NewEnvelope(op, nil, err)
		data, _ = json.Marshal(env)
	}
	return &sdk.CallToolResult{
		IsError: true,
		Content: []sdk.Content{&sdk.TextContent{Text: string(data)}},
	}
}

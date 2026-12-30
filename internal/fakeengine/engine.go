// Package fakeengine is a complete engine.Engine for tests, with no
// database behind it: a fake server that holds databases in memory and
// listens on the loopback address, or a database in a file. Its dump and
// load tools are real processes (the test binary, run again), so running a
// plan is exercised for real: pipes, private files, killed loads, progress.
//
// A package whose tests use the tools calls RunToolIfAsked first thing in
// its TestMain, and gives siphon LookPath to find them.
package fakeengine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
)

// The kinds of the fake engine: one with servers, one with files.
const (
	Kind     engine.Kind = "fake"
	FileKind engine.Kind = "fakefile"
)

// DefaultVersion is the version a server has when it is given none, which is
// the one the tools are made for.
const DefaultVersion = "fake 1.0"

// DefaultPort is the fake server's port when a target names none. Nothing
// listens there; a test gives the port its Server has.
const DefaultPort = 7

// Options configures an Engine.
type Options struct {
	// Files makes the engine one whose database is a file (like SQLite):
	// no servers, no network, one writer.
	Files bool
	// Without turns capabilities off, to see what is refused.
	NoSnapshot, NoLock, NoParallelData, NoCreateDatabase, NoDefiners bool
	// ToolAliases are other names of the tools (DumpTool, LoadTool).
	ToolAliases map[string][]string
}

// Engine is the fake engine.
type Engine struct {
	opts Options
}

// New returns a fake engine.
func New(opts Options) *Engine { return &Engine{opts: opts} }

var _ engine.Engine = (*Engine)(nil)

// Kind is Kind, or FileKind for files.
func (e *Engine) Kind() engine.Kind {
	if e.opts.Files {
		return FileKind
	}
	return Kind
}

// Caps declares what the engine does.
func (e *Engine) Caps() engine.Caps {
	return engine.Caps{
		Servers:        !e.opts.Files,
		Network:        !e.opts.Files,
		DefaultPort:    map[bool]int{false: DefaultPort, true: 0}[e.opts.Files],
		Snapshot:       !e.opts.NoSnapshot,
		Lock:           !e.opts.NoLock,
		ParallelData:   !e.opts.Files && !e.opts.NoParallelData,
		CreateDatabase: !e.opts.NoCreateDatabase,
		Definers:       !e.opts.NoDefiners,
	}
}

// ToolSocket is empty: the fake tools take a socket by any name.
func (e *Engine) ToolSocket(int) string { return "" }

// Open starts a session over link. A file that is missing is created, as
// a file engine does.
func (e *Engine) Open(ctx context.Context, link engine.Link, database string) (engine.Session, error) {
	if e.opts.Files {
		path := link.Tools().Path
		if path == "" {
			return nil, errors.New("fakefile: the link gives no file")
		}
		b, err := openFile(path)
		if err != nil {
			return nil, err
		}
		return &Session{b: b, files: true}, nil
	}
	conn, err := link.Dial(ctx)
	if err != nil {
		return nil, err
	}
	login := link.Login()
	b, err := dialServer(ctx, conn, request{
		User: login.User, Password: login.Password, Preauthenticated: login.Preauthenticated, Database: database,
	})
	if err != nil {
		return nil, err
	}
	return &Session{b: b, database: database}, nil
}

// Planner returns the engine's planner.
func (e *Engine) Planner() engine.Planner {
	return &Planner{files: e.opts.Files, caps: e.Caps(), aliases: e.opts.ToolAliases}
}

// Series is the two numbers of a fake version.
func (e *Engine) Series(serverVersion string) []int {
	return enginekit.VersionNumbers(serverVersion, 2)
}

// CheckTool warns of a server that is not of the tools' version.
func (e *Engine) CheckTool(toolVersion, serverVersion string) []engine.Notice {
	if e.opts.Files || toolVersion != toolVersionText || serverVersion == DefaultVersion {
		return nil
	}
	return []engine.Notice{{
		Code: engine.NoticeToolOlder, Subject: DumpTool,
		Text: fmt.Sprintf("the dump tool is %s and the server %s", toolVersion, serverVersion),
	}}
}

// Session is a session of the fake engine.
type Session struct {
	b        backend
	database string
	files    bool
}

var (
	_ engine.Session  = (*Session)(nil)
	_ engine.Executor = (*Session)(nil)
)

func (s *Session) Version(ctx context.Context) (string, error) {
	resp, err := s.b.do(ctx, request{Op: "version"})
	if err != nil {
		return "", err
	}
	return resp.Version, nil
}

func (s *Session) Inventory(ctx context.Context, _ engine.InventoryOptions) (*engine.Inventory, error) {
	resp, err := s.b.do(ctx, request{Op: "inventory"})
	if err != nil {
		return nil, err
	}
	return resp.Inventory, nil
}

func (s *Session) Query(ctx context.Context, statement string, opts engine.QueryOptions) (*engine.QueryResult, error) {
	resp, err := s.b.do(ctx, request{Op: "query", Statement: statement, Options: opts})
	if err != nil {
		return nil, err
	}
	return resp.Result, nil
}

// Execute runs the statements on a copy of the database, and puts that in its
// place when all of them ran.
func (s *Session) Execute(ctx context.Context, statements []string, opts engine.ExecuteOptions) ([]engine.QueryResult, error) {
	resp, err := s.b.do(ctx, request{Op: "execute", Execute: statements, Options: opts.Query()})
	if err != nil {
		return nil, err
	}
	if resp.Failed > 0 {
		return nil, &engine.StatementError{Statement: resp.Failed, Err: errors.New(resp.Why)}
	}
	return resp.Results, nil
}

// Facts are the key ranges of the tables a spec chunks.
type Facts struct {
	Ranges map[string]enginekit.KeyRange
}

func (s *Session) Facts(ctx context.Context, spec engine.Spec) (engine.Facts, error) {
	var tables []string
	for _, work := range spec.Tables {
		if _, ok := enginekit.ChunkKey(spec, work, isInteger); ok {
			tables = append(tables, work.Table.String())
		}
	}
	if len(tables) == 0 {
		return Facts{}, nil
	}
	resp, err := s.b.do(ctx, request{Op: "facts", Tables: tables})
	if err != nil {
		return nil, err
	}
	return Facts{Ranges: resp.Ranges}, nil
}

// SameDatabase compares what each session's server calls the database.
func (s *Session) SameDatabase(ctx context.Context, other engine.Session) (bool, error) {
	o, ok := other.(*Session)
	if !ok {
		return false, nil
	}
	here, err := s.b.do(ctx, request{Op: "identity"})
	if err != nil {
		return false, err
	}
	there, err := o.b.do(ctx, request{Op: "identity"})
	if err != nil {
		return false, err
	}
	return here.Identity == there.Identity, nil
}

func (s *Session) Databases(ctx context.Context) ([]engine.Database, error) {
	if s.files {
		return nil, engine.ErrUnsupported
	}
	resp, err := s.b.do(ctx, request{Op: "databases"})
	if err != nil {
		return nil, err
	}
	return resp.Databases, nil
}

func (s *Session) CreateDatabase(ctx context.Context, db engine.Database) ([]engine.Notice, error) {
	if s.files {
		return nil, engine.ErrUnsupported
	}
	if _, err := s.b.do(ctx, request{Op: "create-database", Create: &db}); err != nil {
		return nil, err
	}
	var notices []engine.Notice
	if db.Collation != "" {
		notices = append(notices, engine.Notice{
			Code: engine.NoticeCollationNotKept, Subject: db.Name,
			Text: fmt.Sprintf("the fake server has no collations; %s is not kept", db.Collation),
		})
	}
	return notices, nil
}

func (s *Session) DropDatabase(ctx context.Context, name string) error {
	if s.files {
		return engine.ErrUnsupported
	}
	_, err := s.b.do(ctx, request{Op: "drop-database", Create: &engine.Database{Name: name}})
	return err
}

func (s *Session) Close() error { return s.b.close() }

// reduceError keeps a load's message and drops the statement it quotes.
func reduceError(stderr string) string {
	var lines []string
	for line := range strings.SplitSeq(stderr, "\n") {
		if message, _, quoted := strings.Cut(line, ", in statement: "); quoted {
			line = message
		}
		lines = append(lines, line)
	}
	return enginekit.Excerpt(strings.Join(lines, "\n"))
}

package engine

import (
	"context"
	"errors"
	"io"
)

// ErrUnsupported is returned for what an engine cannot do. The library
// checks Caps first, so seeing it means a request got past that check.
var ErrUnsupported = errors.New("not supported by this engine")

// Engine is one database engine. The library is given its engines
// (siphon.Options.Engines); there is no registry.
type Engine interface {
	Kind() Kind
	Caps() Caps
	// ToolSocket is the file name a client program looks for a socket by,
	// for a server on port: PostgreSQL clients find .s.PGSQL.<port> in a
	// directory. Empty when the name does not matter.
	ToolSocket(port int) string
	// Open starts a session for the Go driver over link, in database, or
	// on the server when database is empty.
	Open(ctx context.Context, link Link, database string) (Session, error)
	// Planner returns the engine's planner.
	Planner() Planner
}

// Session is a connection of the engine's Go driver.
type Session interface {
	Ping(ctx context.Context) error
	// Version is the server's version as it reports it.
	Version(ctx context.Context) (string, error)
	// Inventory lists what the database holds.
	Inventory(ctx context.Context) (*Inventory, error)
	// Query runs one statement.
	Query(ctx context.Context, statement string, opts QueryOptions) (*QueryResult, error)
	// Facts gathers what the planner needs to know about the source beyond
	// its inventory, for spec: key ranges to chunk by, dependency order,
	// sequences, which views call which functions. Planning itself then
	// touches no database.
	Facts(ctx context.Context, spec Spec) (Facts, error)
	// Databases lists the databases on the server the user can see,
	// leaving out the server's own. ErrUnsupported without Caps.Servers.
	Databases(ctx context.Context) ([]Database, error)
	// CreateDatabase makes an empty database named db.Name, with db's
	// character set and collation where the server knows them, and says
	// what it could not keep. ErrUnsupported without Caps.CreateDatabase.
	CreateDatabase(ctx context.Context, db Database) ([]Notice, error)
	// DropDatabase drops the database named, and all it holds. The server's
	// own databases are refused. ErrUnsupported without Caps.Servers.
	DropDatabase(ctx context.Context, name string) error
	Close() error
}

// Facts is what an engine's session gathered for its planner. Only that
// engine reads it.
type Facts any

// Planner turns a Spec into the commands that carry it out. It is pure: the
// same spec, facts and access give the same plan, and nothing is connected
// to, run or written while planning.
type Planner interface {
	// Dump plans reading spec from the source that src reaches.
	Dump(spec Spec, facts Facts, src ToolAccess) (*DumpPlan, error)
	// Loader plans the command that loads a dump into the destination that
	// dst reaches. One command serves every step.
	Loader(dst ToolAccess) (*Loader, error)
	// Rewrite returns the stream rewrite a step names.
	Rewrite(id RewriteID) (Rewrite, error)
	// ReduceError shortens a tool's error output to what a person needs. The
	// MariaDB client quotes the statement that failed, rows included.
	ReduceError(stderr string) string
}

// Rewrite changes a dump's stream on its way to the load or the file, such
// as stripping definers.
type Rewrite func(r io.Reader, w io.Writer) error

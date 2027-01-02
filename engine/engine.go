package engine

import (
	"context"
	"errors"
)

// ErrUnsupported is returned for what an engine cannot do. The library
// checks Caps first, so seeing it means a request got past that check.
var ErrUnsupported = errors.New("not supported by this engine")

// ErrNoSuchDatabase: the database does not exist. A server may say the same
// of one its user may not use.
var ErrNoSuchDatabase = errors.New("database does not exist")

// ErrReadOnly: something would be written where nothing may be.
var ErrReadOnly = errors.New("read-only")

// ErrInvalidFilter: a condition given for rows is not one condition.
var ErrInvalidFilter = errors.New("invalid row filter")

// ErrCodeHidden: the user may see that there are routines, and not what they
// are made of, so they cannot be dumped.
var ErrCodeHidden = errors.New("the code of routines may not be read")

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
	// on the server when database is empty. It has connected and logged in
	// when it returns; a database that is not there is ErrNoSuchDatabase.
	Open(ctx context.Context, link Link, database string) (Session, error)
	// CheckTool says what is to be feared of dumping a server of
	// serverVersion (Session.Version) with a dump tool that printed
	// toolVersion for --version. Versions it cannot read are no notice.
	CheckTool(toolVersion, serverVersion string) []Notice
	// Series reads the release series out of a server's version: the numbers
	// that differ between servers that understand different things (11, 8
	// for MariaDB 11.8.10; 17 for PostgreSQL 17.6). It is nil when they
	// cannot be read.
	Series(serverVersion string) []int
	// Planner returns the engine's planner.
	Planner() Planner
}

// Session is a connection of the engine's Go driver.
type Session interface {
	// Version is the server's version as it reports it.
	Version(ctx context.Context) (string, error)
	// Inventory lists what the database holds.
	Inventory(ctx context.Context, opts InventoryOptions) (*Inventory, error)
	// Query runs one statement.
	Query(ctx context.Context, statement string, opts QueryOptions) (*QueryResult, error)
	// Facts gathers what the planner needs to know about the source beyond
	// its inventory, for spec: key ranges to chunk by, dependency order,
	// sequences, which views call which functions. Planning itself then
	// touches no database.
	Facts(ctx context.Context, spec Spec) (Facts, error)
	// SameDatabase reports whether other, a session of the same engine, is on
	// the very database this one is on, however each was reached: by another
	// name of the host, a socket, or a tunnel.
	SameDatabase(ctx context.Context, other Session) (bool, error)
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

// BrokenViews is a Session that can tell which views no longer work, because
// something they use or the user that owns them is gone. The dump tool of such
// a server fails on one.
type BrokenViews interface {
	BrokenViews(ctx context.Context, views []Object) ([]BrokenView, error)
}

// BrokenView is a view that no longer works, and why.
type BrokenView struct {
	Object
	Why string
}

// LoadChecker is a Session that can tell, without writing anything, what of a
// move its server would refuse. It may be on the server alone, when the
// database is still to be made.
type LoadChecker interface {
	// CheckLoad looks at what of spec is not tables or rows. from is the
	// session spec is read from. It is nil for a backup, of which is known
	// only that it may hold routines, and which tables it has triggers of.
	CheckLoad(ctx context.Context, from Session, spec Spec) ([]Obstacle, error)
}

// Obstacle is something in the way of a move.
type Obstacle struct {
	Notice
	// Blocks is set when a whole kind of object is certain to be refused, and
	// something other than the objects has to be changed first.
	Blocks bool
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
	// dst reaches. One command serves every step, but for Loader.Onward.
	Loader(dst ToolAccess) (*Loader, error)
	// ReduceError shortens a tool's error output to what a person needs. The
	// MariaDB client quotes the statement that failed, rows included.
	ReduceError(stderr string) string
}

// Divider is a Planner of an engine whose dumps have the definitions of
// everything together, in steps that cover all of a move (CoverAll), and
// that can take those apart, so that part of a backup can be restored. The
// backup of an engine without it that has such a step is restored whole.
type Divider interface {
	Planner
	// Divide returns what is loaded of each of a backup's definitions, given
	// in the order they load, to restore part of it. A backup it cannot take
	// apart with certainty is an error, and nothing is loaded.
	Divide(part Part, definitions []Definitions) (*Division, error)
}

// Part is the part of a backup that is restored.
type Part struct {
	// Tables are the tables that are restored, and LeftOut the others that
	// the backup holds.
	Tables, LeftOut []Object
	// Scoped is set when the tables were named: of the rest of the database
	// only what they need comes with them, where the destination does not
	// have it. Otherwise all of it does.
	Scoped bool
	// View says whether a view is restored.
	View func(Object) bool
	// Routines and Triggers say whether those are. Routines that something
	// restored needs come where the destination does not have them.
	Routines, Triggers bool
}

// Definitions are the content of a step of a backup that covers everything.
type Definitions struct {
	Phase Phase
	SQL   []byte
}

// Division is what of a backup's definitions is loaded.
type Division struct {
	// SQL is what is loaded of each of the definitions, in their order.
	SQL     [][]byte
	Notices []Notice
}

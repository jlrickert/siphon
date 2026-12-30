package engine

// Kind identifies a database engine.
type Kind string

// The engines siphon knows.
const (
	MariaDB    Kind = "mariadb"
	PostgreSQL Kind = "postgresql"
	SQLite     Kind = "sqlite"
)

// Kinds returns every engine siphon knows, in a fixed order.
func Kinds() []Kind { return []Kind{MariaDB, PostgreSQL, SQLite} }

// Valid reports whether k names a known engine.
func (k Kind) Valid() bool {
	switch k {
	case MariaDB, PostgreSQL, SQLite:
		return true
	}
	return false
}

// Caps is what an engine can do, declared once by the engine. The library
// checks a request against it before connecting to anything, so an option
// the engine cannot honour is refused up front, never ignored.
type Caps struct {
	// Servers: a connection may be a server that holds many databases, and a
	// reference names one of them (dev:shop). Without it a target is one
	// database (a SQLite file).
	Servers bool
	// Network: the engine is reached over the network, so a target may go
	// through an SSH host. Without it the target is a file on this machine.
	Network bool
	// DefaultPort is the port a server listens on when a target names none.
	DefaultPort int
	// Snapshot: a dump can read the whole selection in one consistent
	// transaction.
	Snapshot bool
	// Lock: a dump can lock the tables it reads.
	Lock bool
	// ParallelData: data steps may run at the same time. Without it a
	// database has one writer.
	ParallelData bool
	// CreateDatabase: a missing destination database can be made.
	CreateDatabase bool
	// Definers: objects carry an owner or definer that a move may keep or
	// strip.
	Definers bool
	// Others: the engine keeps objects besides tables, views, triggers,
	// routines and events (types, sequences, extensions) that move with
	// routines.
	Others bool
	// TriggersOfTables: a trigger is part of its table. Its name is the
	// table's own, so other tables may have one of the same name, and it
	// moves only with its table. Without it a trigger is an object of the
	// database, and can move alone.
	TriggersOfTables bool
}

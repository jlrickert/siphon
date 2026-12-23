package engine

// Inventory is what a database holds.
type Inventory struct {
	Tables   []Table   `json:"tables"`
	Views    []Object  `json:"views"`
	Routines []Routine `json:"routines"`
	Triggers []Trigger `json:"triggers"`
	Events   []Object  `json:"events"`
}

// Object names something in a database. Schema is empty for engines
// without schemas inside a database, and for an engine's default schema.
type Object struct {
	Schema string `json:"schema,omitempty"`
	Name   string `json:"name"`
}

// String is how an object is known everywhere: its name, with the schema in
// front when there is one (audit.log). Unit names, row filters keyed by
// table and a manifest's tables all use it.
func (o Object) String() string {
	if o.Schema == "" {
		return o.Name
	}
	return o.Schema + "." + o.Name
}

// Table is a base table. Rows and Bytes are the engine's estimates, good for
// planning and progress, not for verification.
type Table struct {
	Object
	Rows       int64    `json:"rows"`
	Bytes      int64    `json:"bytes"`
	PrimaryKey []string `json:"primary_key,omitempty"`
	Columns    []Column `json:"columns,omitempty"`
	// Parents are the tables this one is a partition or a child of, however
	// far up: its rows are theirs too. Empty on engines without either.
	Parents []Object `json:"parents,omitempty"`
}

// Column returns the named column and whether the table has it.
func (t Table) Column(name string) (Column, bool) {
	for _, c := range t.Columns {
		if c.Name == name {
			return c, true
		}
	}
	return Column{}, false
}

// Column is a column of a table.
type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// Routine is a stored procedure or function.
type Routine struct {
	Object
	Type RoutineType `json:"type"`
}

// RoutineType tells procedures from functions.
type RoutineType string

const (
	Procedure RoutineType = "procedure"
	Function  RoutineType = "function"
)

// Trigger is a trigger and the table it fires on, as that table's
// Object.String.
type Trigger struct {
	Object
	Table string `json:"table"`
}

// Database is one database on a server.
type Database struct {
	Name string `json:"name"`
	// Size is what its tables and indexes take, as the server estimates it;
	// zero when the user may not see it.
	Size      int64  `json:"size"`
	Charset   string `json:"charset,omitempty"`
	Collation string `json:"collation,omitempty"`
}

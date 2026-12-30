package fakeengine

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/jlrickert/siphon/engine"
)

// DB is one fake database: what it holds, as plain data that encodes as
// JSON, so a file can hold it and a server can send it.
type DB struct {
	Charset  string              `json:"charset,omitempty"`
	Tables   map[string]*Table   `json:"tables"`
	Views    map[string]*Object  `json:"views"`
	Routines map[string]*Routine `json:"routines"`
	Triggers map[string]*Trigger `json:"triggers"`
	Events   map[string]*Object  `json:"events"`
	// Cleanups counts the cleanup statements the database was sent, so a
	// test can see one arrived.
	Cleanups int `json:"cleanups,omitempty"`
}

// Table is a table: its definition and its rows, every value as text.
type Table struct {
	Def  TableDef   `json:"def"`
	Rows [][]string `json:"rows"`
}

// TableDef is a table's definition.
type TableDef struct {
	Name       string          `json:"name"`
	Columns    []engine.Column `json:"columns"`
	PrimaryKey []string        `json:"primary_key,omitempty"`
}

// Object is a view or an event.
type Object struct {
	Definer string `json:"definer,omitempty"`
}

// Routine is a procedure or function.
type Routine struct {
	Type    engine.RoutineType `json:"type"`
	Definer string             `json:"definer,omitempty"`
}

// Trigger fires on a table.
type Trigger struct {
	Table   string `json:"table"`
	Definer string `json:"definer,omitempty"`
}

// NewDB returns an empty database.
func NewDB() *DB {
	return &DB{
		Tables: map[string]*Table{}, Views: map[string]*Object{}, Routines: map[string]*Routine{},
		Triggers: map[string]*Trigger{}, Events: map[string]*Object{},
	}
}

// Clone returns a deep copy of db.
func (db *DB) Clone() *DB {
	data, err := json.Marshal(db)
	if err != nil {
		panic(err)
	}
	out := NewDB()
	if err := json.Unmarshal(data, out); err != nil {
		panic(err)
	}
	out.normalize()
	return out
}

func (db *DB) normalize() {
	if db.Tables == nil {
		db.Tables = map[string]*Table{}
	}
	if db.Views == nil {
		db.Views = map[string]*Object{}
	}
	if db.Routines == nil {
		db.Routines = map[string]*Routine{}
	}
	if db.Triggers == nil {
		db.Triggers = map[string]*Trigger{}
	}
	if db.Events == nil {
		db.Events = map[string]*Object{}
	}
}

// IsEmpty reports whether db holds nothing.
func (db *DB) IsEmpty() bool {
	return len(db.Tables)+len(db.Views)+len(db.Routines)+len(db.Triggers)+len(db.Events) == 0
}

// Size is what db's values take, roughly.
func (db *DB) Size() int64 {
	var n int64
	for _, t := range db.Tables {
		n += t.bytes()
	}
	return n
}

func (t *Table) bytes() int64 {
	var n int64
	for _, row := range t.Rows {
		for _, v := range row {
			n += int64(len(v)) + 1
		}
	}
	return n
}

func (t *Table) column(name string) int {
	for i, c := range t.Def.Columns {
		if c.Name == name {
			return i
		}
	}
	return -1
}

// Inventory lists what db holds, sorted by name.
func (db *DB) Inventory() *engine.Inventory {
	inv := &engine.Inventory{Tables: []engine.Table{}, Views: []engine.Object{}, Routines: []engine.Routine{}, Triggers: []engine.Trigger{}, Events: []engine.Object{}}
	for _, name := range sortedKeys(db.Tables) {
		t := db.Tables[name]
		inv.Tables = append(inv.Tables, engine.Table{
			Object: engine.Object{Name: name}, Rows: int64(len(t.Rows)), Bytes: t.bytes(),
			PrimaryKey: t.Def.PrimaryKey, Columns: t.Def.Columns,
		})
	}
	for _, name := range sortedKeys(db.Views) {
		inv.Views = append(inv.Views, engine.Object{Name: name})
	}
	for _, name := range sortedKeys(db.Routines) {
		inv.Routines = append(inv.Routines, engine.Routine{Object: engine.Object{Name: name}, Type: db.Routines[name].Type})
	}
	for _, name := range sortedKeys(db.Triggers) {
		inv.Triggers = append(inv.Triggers, engine.Trigger{Object: engine.Object{Name: name}, Table: engine.Object{Name: db.Triggers[name].Table}})
	}
	for _, name := range sortedKeys(db.Events) {
		inv.Events = append(inv.Events, engine.Object{Name: name})
	}
	return inv
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Statement is one line of a fake dump: what a load does, as JSON.
type Statement struct {
	Op string `json:"op"`
	// Name is the object the statement is about.
	Name string `json:"name,omitempty"`
	// Table is the definition create-table makes.
	Table *TableDef `json:"table,omitempty"`
	// Values are the row insert adds.
	Values []string `json:"values,omitempty"`
	// Type is a routine's; On is a trigger's table.
	Type    engine.RoutineType `json:"type,omitempty"`
	On      string             `json:"on,omitempty"`
	Definer string             `json:"definer,omitempty"`
}

// The operations of a statement.
const (
	OpDropTable     = "drop-table"
	OpCreateTable   = "create-table"
	OpTruncate      = "truncate"
	OpInsert        = "insert"
	OpDropView      = "drop-view"
	OpCreateView    = "create-view"
	OpDropRoutine   = "drop-routine"
	OpCreateRoutine = "create-routine"
	OpDropTrigger   = "drop-trigger"
	OpCreateTrigger = "create-trigger"
	OpDropEvent     = "drop-event"
	OpCreateEvent   = "create-event"
	// OpCleanup is what a views step sends when it did not finish.
	OpCleanup = "cleanup"
	// OpFail fails the load that reads it, with Name as the message. Tests
	// put it in a stream to make a load fail.
	OpFail = "fail"
)

// Line is s as a line of a dump.
func (s Statement) Line() string {
	data, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(data) + "\n"
}

// Apply carries out statements on db, all or none: on an error db is left
// as it was. The error quotes the statement that failed, rows and all, as
// real client programs do.
func (db *DB) Apply(statements []Statement) (*DB, error) {
	next := db.Clone()
	for _, s := range statements {
		if err := next.apply(s); err != nil {
			return db, fmt.Errorf("ERROR: %v, in statement: %s", err, strings.TrimSpace(s.Line()))
		}
	}
	return next, nil
}

func (db *DB) apply(s Statement) error {
	switch s.Op {
	case OpDropTable:
		delete(db.Tables, s.Name)
		for name, trigger := range db.Triggers {
			if trigger.Table == s.Name {
				delete(db.Triggers, name)
			}
		}
	case OpCreateTable:
		if s.Table == nil {
			return fmt.Errorf("create-table without a definition")
		}
		if _, ok := db.Tables[s.Table.Name]; ok {
			return fmt.Errorf("table %s already exists", s.Table.Name)
		}
		db.Tables[s.Table.Name] = &Table{Def: *s.Table, Rows: [][]string{}}
	case OpTruncate:
		t, ok := db.Tables[s.Name]
		if !ok {
			return fmt.Errorf("no such table %s", s.Name)
		}
		t.Rows = [][]string{}
	case OpInsert:
		t, ok := db.Tables[s.Name]
		if !ok {
			return fmt.Errorf("no such table %s", s.Name)
		}
		if len(s.Values) != len(t.Def.Columns) {
			return fmt.Errorf("%s has %d columns, and the row %d values", s.Name, len(t.Def.Columns), len(s.Values))
		}
		if key := t.key(s.Values); key != "" {
			for _, row := range t.Rows {
				if t.key(row) == key {
					return fmt.Errorf("duplicate key %s in %s", key, s.Name)
				}
			}
		}
		t.Rows = append(t.Rows, append([]string(nil), s.Values...))
	case OpDropView:
		delete(db.Views, s.Name)
	case OpCreateView:
		db.Views[s.Name] = &Object{Definer: s.Definer}
	case OpDropRoutine:
		delete(db.Routines, s.Name)
	case OpCreateRoutine:
		db.Routines[s.Name] = &Routine{Type: s.Type, Definer: s.Definer}
	case OpDropTrigger:
		delete(db.Triggers, s.Name)
	case OpCreateTrigger:
		if _, ok := db.Tables[s.On]; !ok {
			return fmt.Errorf("no such table %s for trigger %s", s.On, s.Name)
		}
		db.Triggers[s.Name] = &Trigger{Table: s.On, Definer: s.Definer}
	case OpDropEvent:
		delete(db.Events, s.Name)
	case OpCreateEvent:
		db.Events[s.Name] = &Object{Definer: s.Definer}
	case OpCleanup:
		db.Cleanups++
	case OpFail:
		return fmt.Errorf("%s", s.Name)
	default:
		return fmt.Errorf("unknown statement %q", s.Op)
	}
	return nil
}

// key is a row's primary key, or "" when the table has none.
func (t *Table) key(row []string) string {
	if len(t.Def.PrimaryKey) == 0 {
		return ""
	}
	parts := make([]string, len(t.Def.PrimaryKey))
	for i, column := range t.Def.PrimaryKey {
		if c := t.column(column); c >= 0 && c < len(row) {
			parts[i] = row[c]
		}
	}
	return strings.Join(parts, ",")
}

// DumpRequest is what a dump reads. It travels as one argument of the dump
// program, as JSON.
type DumpRequest struct {
	// Kind is schema, data, triggers, routines, events, views or snapshot.
	Kind string `json:"kind"`
	// Table is the table of a schema, data or triggers dump.
	Table string `json:"table,omitempty"`
	// Conditions and Tail narrow the rows of a data dump, as
	// enginekit.Render writes them.
	Conditions []string `json:"conditions,omitempty"`
	Tail       string   `json:"tail,omitempty"`
	// The objects of a triggers, routines, events, views or snapshot dump.
	Tables   []string `json:"tables,omitempty"`
	Triggers []string `json:"triggers,omitempty"`
	Routines []string `json:"routines,omitempty"`
	Events   []string `json:"events,omitempty"`
	Views    []string `json:"views,omitempty"`
	// Structure and Data say what a snapshot holds.
	Structure bool `json:"structure,omitempty"`
	Data      bool `json:"data,omitempty"`
}

// Dump returns the statements that recreate what req names.
func (db *DB) Dump(req DumpRequest) ([]Statement, error) {
	var out []Statement
	table := func(name string) (*Table, error) {
		t, ok := db.Tables[name]
		if !ok {
			return nil, fmt.Errorf("no such table %s", name)
		}
		return t, nil
	}
	schema := func(name string) error {
		t, err := table(name)
		if err != nil {
			return err
		}
		def := t.Def
		out = append(out, Statement{Op: OpDropTable, Name: name}, Statement{Op: OpCreateTable, Table: &def})
		return nil
	}
	data := func(name string, conditions []string, tail string) error {
		t, err := table(name)
		if err != nil {
			return err
		}
		rows, err := t.Select(conditions, tail)
		if err != nil {
			return err
		}
		for _, row := range rows {
			out = append(out, Statement{Op: OpInsert, Name: name, Values: row})
		}
		return nil
	}
	triggers := func(names []string) error {
		for _, name := range names {
			trigger, ok := db.Triggers[name]
			if !ok {
				return fmt.Errorf("no such trigger %s", name)
			}
			out = append(out, Statement{Op: OpDropTrigger, Name: name},
				Statement{Op: OpCreateTrigger, Name: name, On: trigger.Table, Definer: trigger.Definer})
		}
		return nil
	}
	routines := func(names []string) error {
		for _, name := range names {
			routine, ok := db.Routines[name]
			if !ok {
				return fmt.Errorf("no such routine %s", name)
			}
			out = append(out, Statement{Op: OpDropRoutine, Name: name},
				Statement{Op: OpCreateRoutine, Name: name, Type: routine.Type, Definer: routine.Definer})
		}
		return nil
	}
	objects := func(names []string, m map[string]*Object, what, drop, create string) error {
		for _, name := range names {
			object, ok := m[name]
			if !ok {
				return fmt.Errorf("no such %s %s", what, name)
			}
			out = append(out, Statement{Op: drop, Name: name}, Statement{Op: create, Name: name, Definer: object.Definer})
		}
		return nil
	}

	var err error
	switch req.Kind {
	case "schema":
		err = schema(req.Table)
	case "data":
		err = data(req.Table, req.Conditions, req.Tail)
	case "triggers":
		err = triggers(req.Triggers)
	case "routines":
		err = routines(req.Routines)
	case "events":
		err = objects(req.Events, db.Events, "event", OpDropEvent, OpCreateEvent)
	case "views":
		err = objects(req.Views, db.Views, "view", OpDropView, OpCreateView)
	case "snapshot":
		for _, name := range req.Tables {
			if req.Structure {
				if err = schema(name); err != nil {
					return nil, err
				}
			}
			if req.Data {
				if err = data(name, nil, ""); err != nil {
					return nil, err
				}
			}
		}
		if err = triggers(req.Triggers); err == nil {
			if err = routines(req.Routines); err == nil {
				if err = objects(req.Events, db.Events, "event", OpDropEvent, OpCreateEvent); err == nil {
					err = objects(req.Views, db.Views, "view", OpDropView, OpCreateView)
				}
			}
		}
	default:
		err = fmt.Errorf("unknown dump %q", req.Kind)
	}
	return out, err
}

// Select returns the rows that meet every condition, keeping only what tail
// (" ORDER BY … DESC LIMIT n") keeps, in primary key order.
func (t *Table) Select(conditions []string, tail string) ([][]string, error) {
	var where []*expr
	for _, c := range conditions {
		e, err := parseCondition(c)
		if err != nil {
			return nil, fmt.Errorf("condition %q: %w", c, err)
		}
		where = append(where, e)
	}
	var rows [][]string
	for _, row := range t.Rows {
		keep := true
		for _, e := range where {
			ok, err := e.eval(t, row)
			if err != nil {
				return nil, err
			}
			if !ok {
				keep = false
				break
			}
		}
		if keep {
			rows = append(rows, row)
		}
	}
	if tail = strings.TrimSpace(tail); tail != "" {
		order, limit, err := parseTail(tail)
		if err != nil {
			return nil, err
		}
		if len(order) > 0 {
			if err := t.sortBy(rows, order, true); err != nil {
				return nil, err
			}
		}
		if limit >= 0 && len(rows) > limit {
			rows = rows[:limit]
		}
	}
	if len(t.Def.PrimaryKey) > 0 {
		if err := t.sortBy(rows, t.Def.PrimaryKey, false); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func (t *Table) sortBy(rows [][]string, columns []string, desc bool) error {
	indexes := make([]int, len(columns))
	for i, column := range columns {
		if indexes[i] = t.column(column); indexes[i] < 0 {
			return fmt.Errorf("no column %s in %s", column, t.Def.Name)
		}
	}
	sort.SliceStable(rows, func(a, b int) bool {
		for _, i := range indexes {
			if c := compareValues(rows[a][i], rows[b][i]); c != 0 {
				return (c < 0) != desc
			}
		}
		return false
	})
	return nil
}

// parseTail reads " ORDER BY "a" DESC, "b" DESC LIMIT n".
func parseTail(tail string) (order []string, limit int, err error) {
	limit = -1
	upper := strings.ToUpper(tail)
	if i := strings.LastIndex(upper, "LIMIT "); i >= 0 {
		if limit, err = strconv.Atoi(strings.TrimSpace(tail[i+len("LIMIT "):])); err != nil {
			return nil, 0, fmt.Errorf("tail %q: %w", tail, err)
		}
		tail, upper = strings.TrimSpace(tail[:i]), strings.TrimSpace(upper[:i])
	}
	if tail == "" {
		return nil, limit, nil
	}
	if !strings.HasPrefix(upper, "ORDER BY ") {
		return nil, 0, fmt.Errorf("tail %q: cannot read it", tail)
	}
	for term := range strings.SplitSeq(tail[len("ORDER BY "):], ",") {
		term = strings.TrimSpace(term)
		term = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(term, " DESC"), " desc"))
		order = append(order, strings.Trim(term, `"`))
	}
	return order, limit, nil
}

// compareValues compares two values as numbers when both are, and as text
// otherwise.
func compareValues(a, b string) int {
	fa, errA := strconv.ParseFloat(a, 64)
	fb, errB := strconv.ParseFloat(b, 64)
	if errA == nil && errB == nil {
		switch {
		case fa < fb:
			return -1
		case fa > fb:
			return 1
		}
		return 0
	}
	return strings.Compare(a, b)
}

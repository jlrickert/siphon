package ops

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
)

// DefaultChunkRows is the size above which a table is split into key ranges,
// on an engine that moves rows in parallel, when a request says nothing
// (ChunkRows 0).
const DefaultChunkRows = 100_000

// Selection chooses the objects and rows of the database a transfer or a
// backup reads. The zero value is the whole database.
type Selection struct {
	Tables  []string `json:"tables,omitempty" yaml:"tables,omitempty" flag:"table" short:"t" jsonschema:"tables to take: names, globs (log_*) or /regular expressions/"`
	Exclude []string `json:"exclude,omitempty" yaml:"exclude,omitempty" jsonschema:"tables to leave out, in the same forms"`
	Groups  []string `json:"groups,omitempty" yaml:"groups,omitempty" flag:"group" jsonschema:"table groups of the configuration to take"`
	Include []string `json:"include,omitempty" yaml:"include,omitempty" jsonschema:"also take these when tables are named: views, routines, events, triggers"`
	Skip    []string `json:"skip,omitempty" yaml:"skip,omitempty" jsonschema:"leave these out: views, routines, events, triggers"`
	Only    []string `json:"only,omitempty" yaml:"only,omitempty" jsonschema:"take just these and no tables: views, routines, events, triggers"`

	Limit int    `json:"limit,omitempty" yaml:"limit,omitempty" jsonschema:"take at most this many rows of each table, the newest"`
	Since string `json:"since,omitempty" yaml:"since,omitempty" jsonschema:"take rows at or after this time: a date (2026-12-01), a timestamp, or an age (7d, 36h)"`
	Until string `json:"until,omitempty" yaml:"until,omitempty" jsonschema:"take rows before this time, in the same forms"`
	// TimeColumn names the time column: COLUMN for every table that has one of
	// that name, or TABLE=COLUMN for one table.
	TimeColumn []string `json:"time_column,omitempty" yaml:"time_column,omitempty" flag:",array" jsonschema:"the time column of since, until and limit: COLUMN for every table that has it, or TABLE=COLUMN"`
	// Where is a raw SQL condition on the rows of a table, by its name.
	Where map[string]string `json:"where,omitempty" yaml:"where,omitempty" jsonschema:"a condition on one table's rows, as TABLE=SQL; the SQL is used as written"`
}

// selection turns s into the library's selection and rows.
func (c *call) selection(s Selection) (siphon.Selection, siphon.Rows, error) {
	tables, exclude, err := c.cfg.GroupPatterns(s.Groups)
	if err != nil {
		return nil, siphon.Rows{}, err
	}
	sel, err := objects(append(tables, s.Tables...), slices.Concat(exclude, s.Exclude), s.Include, s.Skip, s.Only)
	if err != nil {
		return nil, siphon.Rows{}, err
	}
	rows, err := s.rows(c.o.rt.Clock().Now())
	return sel, rows, err
}

// rows is the library's row filter, with ages counted back from now.
func (s Selection) rows(now time.Time) (siphon.Rows, error) {
	rows := siphon.Rows{Limit: s.Limit, Where: s.Where}
	var err error
	if rows.Since, err = parseTime(s.Since, now); err != nil {
		return rows, fmt.Errorf("since: %w", err)
	}
	if rows.Until, err = parseTime(s.Until, now); err != nil {
		return rows, fmt.Errorf("until: %w", err)
	}
	for _, entry := range s.TimeColumn {
		table, column, perTable := strings.Cut(entry, "=")
		switch {
		case !perTable && rows.TimeColumn != "" && rows.TimeColumn != entry:
			return rows, fmt.Errorf("%w: two time columns for every table: %s and %s", errInvalid, rows.TimeColumn, entry)
		case !perTable:
			rows.TimeColumn = entry
		case table == "" || column == "":
			return rows, fmt.Errorf("%w: time_column %q: want COLUMN or TABLE=COLUMN", errInvalid, entry)
		default:
			if rows.TimeColumns == nil {
				rows.TimeColumns = map[string]string{}
			}
			rows.TimeColumns[table] = column
		}
	}
	for table, condition := range s.Where {
		if table == "" || strings.TrimSpace(condition) == "" {
			return rows, fmt.Errorf("%w: where %q: want a table and a condition", errInvalid, table)
		}
	}
	return rows, nil
}

// objects is the library's selection of tables and kinds: Only when only is
// given, Objects when anything else is, nil for the whole database.
func objects(tables, exclude, include, skip, only []string) (siphon.Selection, error) {
	if len(only) > 0 {
		if len(tables) > 0 || len(include) > 0 || len(skip) > 0 {
			return nil, fmt.Errorf("%w: only takes no tables, and goes with no include or skip", errInvalid)
		}
		o := siphon.Only{Exclude: exclude}
		for _, name := range only {
			kind, err := objectKind("only", name)
			if err != nil {
				return nil, err
			}
			o.Kinds = append(o.Kinds, kind)
		}
		return o, nil
	}
	if len(tables) == 0 && len(exclude) == 0 && len(include) == 0 && len(skip) == 0 {
		return nil, nil
	}
	o := siphon.Objects{Tables: tables, Exclude: exclude}
	kinds := map[siphon.ObjectKind]*siphon.Include{
		siphon.KindViews: &o.Views, siphon.KindRoutines: &o.Routines,
		siphon.KindEvents: &o.Events, siphon.KindTriggers: &o.Triggers,
	}
	for _, name := range include {
		kind, err := objectKind("include", name)
		if err != nil {
			return nil, err
		}
		*kinds[kind] = siphon.IncludeYes
	}
	for _, name := range skip {
		kind, err := objectKind("skip", name)
		if err != nil {
			return nil, err
		}
		if *kinds[kind] == siphon.IncludeYes {
			return nil, fmt.Errorf("%w: %s are both included and skipped", errInvalid, name)
		}
		*kinds[kind] = siphon.IncludeNo
	}
	return o, nil
}

// ObjectKinds are the kinds include, skip and only name.
func ObjectKinds() []string {
	return []string{string(siphon.KindViews), string(siphon.KindRoutines), string(siphon.KindEvents), string(siphon.KindTriggers)}
}

func objectKind(key, name string) (siphon.ObjectKind, error) {
	name = strings.TrimSpace(name)
	if !slices.Contains(ObjectKinds(), name) {
		return "", fmt.Errorf("%w: %s: unknown kind %q (%s)", errInvalid, key, name, strings.Join(ObjectKinds(), ", "))
	}
	return siphon.ObjectKind(name), nil
}

// readOf is how a source is read: a snapshot, or table by table with locks and
// chunks. chunkRows 0 is DefaultChunkRows where the engine moves rows in
// parallel, and -1 never splits.
func readOf(snapshot, lock bool, chunkRows int64, caps engine.Caps) (engine.Read, error) {
	switch {
	case chunkRows < -1:
		return nil, fmt.Errorf("%w: chunk_rows is a number of rows, 0 for the default or -1 for never", errInvalid)
	case snapshot && lock:
		return nil, fmt.Errorf("%w: a snapshot is one consistent read, and locks nothing", errInvalid)
	case snapshot && chunkRows > 0:
		return nil, fmt.Errorf("%w: a snapshot is one step, and splits no table", errInvalid)
	case snapshot:
		return engine.Snapshot{}, nil
	case chunkRows == -1:
		chunkRows = 0
	case chunkRows == 0 && caps.ParallelData:
		chunkRows = DefaultChunkRows
	}
	return engine.PerTable{Lock: lock, ChunkRows: chunkRows}, nil
}

// OnErrorValues are what on_error takes.
func OnErrorValues() []string { return []string{"stop", "continue"} }

// continueOnError reads on_error: stop (the default) or continue.
func continueOnError(value string) (bool, error) {
	switch value {
	case "", "stop":
		return false, nil
	case "continue":
		return true, nil
	}
	return false, fmt.Errorf("%w: on_error must be stop or continue, not %q", errInvalid, value)
}

// ages are the units an age is given in.
var ages = map[byte]time.Duration{'m': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour}

// parseTime reads a point in time: an age before now (90m, 36h, 7d, 2w), a
// date, or a timestamp. One without a zone is taken as UTC. The empty string
// is the zero time.
func parseTime(value string, now time.Time) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	last := len(value) - 1
	unit := ages[value[last]]
	if count, err := strconv.ParseUint(value[:last], 10, 31); err == nil && unit > 0 && time.Duration(count) <= math.MaxInt64/unit {
		return now.Add(-time.Duration(count) * unit), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", time.DateTime, "2006-01-02 15:04", time.DateOnly} {
		if t, err := time.Parse(layout, value); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%w: cannot read %q as a time: use a date (2026-12-01), a timestamp, or an age (7d, 36h)", errInvalid, value)
}

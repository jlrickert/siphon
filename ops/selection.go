package ops

import (
	"fmt"
	"strings"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/config"
	"github.com/jlrickert/siphon/engine"
)

// The struct tags of a request say how each option is given:
//
//	json, yaml  its key in MCP input and in a transfer profile; yaml "-"
//	            keeps it out of profiles
//	flag        its flag's name, when it is not the key with - for _; "-"
//	            for an argument that is not a flag; ",array" for a list
//	            given once per value and never split on commas
//	short       its flag's one-letter name
//	jsonschema  what it is, for flags' help, MCP and the config schema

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
	// TimeColumn names the time column: COLUMN for every table that has
	// one of that name, or TABLE=COLUMN for one table.
	TimeColumn []string `json:"time_column,omitempty" yaml:"time_column,omitempty" flag:",array" jsonschema:"the time column of since, until and limit: COLUMN for every table that has it, or TABLE=COLUMN"`
	// Where is a raw SQL condition on the rows of a table, by its name.
	Where map[string]string `json:"where,omitempty" yaml:"where,omitempty" jsonschema:"a condition on one table's rows, as TABLE=SQL; the SQL is used as written"`
}

// selection turns s into the library's selection and rows.
func (c *call) selection(s Selection) (siphon.Selection, siphon.Rows, error) {
	var rows siphon.Rows
	groupTables, groupExclude, err := c.cfg.GroupPatterns(s.Groups)
	if err != nil {
		return nil, rows, err
	}
	sel, err := objects(append(groupTables, s.Tables...), append(groupExclude, s.Exclude...), s.Include, s.Skip, s.Only)
	if err != nil {
		return nil, rows, err
	}

	now := c.o.rt.Clock().Now()
	rows.Limit = s.Limit
	if rows.Since, err = ParseTime(s.Since, now); err != nil {
		return nil, rows, fmt.Errorf("since: %w", err)
	}
	if rows.Until, err = ParseTime(s.Until, now); err != nil {
		return nil, rows, fmt.Errorf("until: %w", err)
	}
	for _, entry := range s.TimeColumn {
		table, column, perTable := strings.Cut(entry, "=")
		switch {
		case !perTable:
			if rows.TimeColumn != "" && rows.TimeColumn != entry {
				return nil, rows, fmt.Errorf("%w: two time columns for every table: %s and %s", errInvalid, rows.TimeColumn, entry)
			}
			rows.TimeColumn = entry
		case table == "" || column == "":
			return nil, rows, fmt.Errorf("%w: time_column %q: want COLUMN or TABLE=COLUMN", errInvalid, entry)
		default:
			if rows.TimeColumns == nil {
				rows.TimeColumns = map[string]string{}
			}
			rows.TimeColumns[table] = column
		}
	}
	for table, condition := range s.Where {
		if table == "" || strings.TrimSpace(condition) == "" {
			return nil, rows, fmt.Errorf("%w: where %q: want a table and a condition", errInvalid, table)
		}
		if rows.Where == nil {
			rows.Where = map[string]string{}
		}
		rows.Where[table] = condition
	}
	return sel, rows, nil
}

// objects is the library's selection of tables and kinds: Only when only
// is given, Objects when anything else is, nil for the whole database.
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
	for _, set := range []struct {
		key   string
		names []string
		value siphon.Include
	}{{"include", include, siphon.IncludeYes}, {"skip", skip, siphon.IncludeNo}} {
		for _, name := range set.names {
			kind, err := objectKind(set.key, name)
			if err != nil {
				return nil, err
			}
			if *kinds[kind] != siphon.IncludeAuto && *kinds[kind] != set.value {
				return nil, fmt.Errorf("%w: %s are both included and skipped", errInvalid, name)
			}
			*kinds[kind] = set.value
		}
	}
	return o, nil
}

// ObjectKinds are the kinds include, skip and only name.
func ObjectKinds() []string { return []string{"views", "routines", "events", "triggers"} }

func objectKind(key, name string) (siphon.ObjectKind, error) {
	switch k := siphon.ObjectKind(strings.TrimSpace(name)); k {
	case siphon.KindViews, siphon.KindRoutines, siphon.KindEvents, siphon.KindTriggers:
		return k, nil
	}
	return "", fmt.Errorf("%w: %s: unknown kind %q (views, routines, events, triggers)", errInvalid, key, name)
}

// readOf is how a source is read: a snapshot, or table by table with locks
// and chunks. chunkRows 0 is DefaultChunkRows where the engine moves rows
// in parallel, and -1 never splits.
func readOf(snapshot, lock bool, chunkRows int64, caps engine.Caps) (engine.Read, error) {
	if snapshot {
		if lock {
			return nil, fmt.Errorf("%w: a snapshot is one consistent read, and locks nothing", errInvalid)
		}
		if chunkRows > 0 {
			return nil, fmt.Errorf("%w: a snapshot is one step, and splits no table", errInvalid)
		}
		return engine.Snapshot{}, nil
	}
	switch {
	case chunkRows < -1:
		return nil, fmt.Errorf("%w: chunk_rows is a number of rows, 0 for the default or -1 for never", errInvalid)
	case chunkRows == -1:
		chunkRows = 0
	case chunkRows == 0 && caps.ParallelData:
		chunkRows = DefaultChunkRows
	}
	return engine.PerTable{Lock: lock, ChunkRows: chunkRows}, nil
}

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

// OnErrorValues are what on_error takes.
func OnErrorValues() []string { return []string{"stop", "continue"} }

// groupNames lists the table groups of cfg, for completion.
func groupNames(cfg *config.Config) []string {
	names := make([]string, 0, len(cfg.TableGroups))
	for name := range cfg.TableGroups {
		names = append(names, name)
	}
	return names
}

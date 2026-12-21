package mariadb

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jlrickert/siphon/engine"
)

// Facts is what the planner needs to know about a source beyond its
// inventory, gathered by Session.Facts for one spec. The zero value is a
// source about which nothing more is known: nothing is split, and nothing
// is warned about.
type Facts struct {
	// Ranges are the lowest and highest primary key of each table the spec
	// splits into chunks, by the table's Object.String.
	Ranges map[string]KeyRange
	// Unsplit are tables that were to be split and could not be, with why:
	// most likely a key beyond what a signed 64-bit integer holds.
	Unsplit map[string]string
	// ViewFunctions are, for each view of a spec that moves views without
	// routines, the stored functions its definition calls.
	ViewFunctions map[string][]string
	// TriggerTables are the tables of a rows-only move that have triggers
	// in the source. The destination most likely has them too, and they
	// fire as the rows load.
	TriggerTables []string
}

// KeyRange is the span of a table's integer primary key.
type KeyRange struct {
	Low, High int64
}

// chunkKey returns the column a table of spec is split by, when it is
// split at all: a read per table with a chunk size it has more rows than,
// no row limit, and a primary key that is one integer column.
func chunkKey(spec engine.Spec, work engine.TableWork) (string, bool) {
	read, _ := spec.Read.(engine.PerTable)
	table := work.Table
	if read.ChunkRows <= 0 || table.Rows <= read.ChunkRows || work.Filter.Limit > 0 || len(table.PrimaryKey) != 1 {
		return "", false
	}
	key := table.PrimaryKey[0]
	if column, ok := table.Column(key); !ok || !isInteger(column.Type) {
		return "", false
	}
	return key, true
}

// Facts gathers what planning spec needs: the key ranges of the tables it
// splits, the functions called by views that move without routines, and,
// for a move of rows only, which tables have triggers.
func (s *session) Facts(ctx context.Context, spec engine.Spec) (engine.Facts, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	defer func() { _ = conn.Close() }()

	facts := Facts{}
	if _, snapshot := spec.Read.(engine.Snapshot); !snapshot {
		for _, work := range spec.Tables {
			key, ok := chunkKey(spec, work)
			if !ok {
				continue
			}
			var low, high sql.NullInt64
			query := "SELECT MIN(" + quoteIdent(key) + "), MAX(" + quoteIdent(key) + ") FROM " + quoteIdent(work.Table.Name)
			if err := conn.QueryRowContext(ctx, query).Scan(&low, &high); err != nil {
				if ctx.Err() != nil {
					return nil, fmt.Errorf("mariadb: reading the key range of %s: %w", work.Table.Name, err)
				}
				// The table still moves, in one piece.
				if facts.Unsplit == nil {
					facts.Unsplit = map[string]string{}
				}
				facts.Unsplit[work.Table.String()] = err.Error()
				continue
			}
			if low.Valid && high.Valid {
				if facts.Ranges == nil {
					facts.Ranges = map[string]KeyRange{}
				}
				facts.Ranges[work.Table.String()] = KeyRange{Low: low.Int64, High: high.Int64}
			}
		}
	}

	if len(spec.Views) > 0 && len(spec.Routines) == 0 {
		if facts.ViewFunctions, err = viewFunctions(ctx, conn, spec.Views); err != nil {
			return nil, err
		}
	}

	if !spec.Content.Structure() && len(spec.Tables) > 0 {
		moved := map[string]bool{}
		for _, work := range spec.Tables {
			moved[work.Table.String()] = true
		}
		err := each(ctx, conn, "listing triggers", `
			SELECT DISTINCT EVENT_OBJECT_TABLE FROM information_schema.TRIGGERS
			WHERE TRIGGER_SCHEMA = DATABASE() ORDER BY EVENT_OBJECT_TABLE`, func(rows *sql.Rows) error {
			var table string
			if err := rows.Scan(&table); err != nil {
				return err
			}
			if moved[table] {
				facts.TriggerTables = append(facts.TriggerTables, table)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return facts, nil
}

// viewFunctions returns the stored functions each of views calls.
func viewFunctions(ctx context.Context, conn *sql.Conn, views []engine.Object) (map[string][]string, error) {
	var functions []string
	err := each(ctx, conn, "listing functions", `
		SELECT ROUTINE_NAME FROM information_schema.ROUTINES
		WHERE ROUTINE_SCHEMA = DATABASE() AND ROUTINE_TYPE = 'FUNCTION' ORDER BY ROUTINE_NAME`, func(rows *sql.Rows) error {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		functions = append(functions, name)
		return nil
	})
	if err != nil || len(functions) == 0 {
		return nil, err
	}
	selected := map[string]bool{}
	for _, view := range views {
		selected[view.Name] = true
	}
	definitions := map[string]string{}
	err = each(ctx, conn, "reading view definitions", `
		SELECT TABLE_NAME, VIEW_DEFINITION FROM information_schema.VIEWS
		WHERE TABLE_SCHEMA = DATABASE() ORDER BY TABLE_NAME`, func(rows *sql.Rows) error {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			return err
		}
		if selected[name] {
			definitions[name] = definition
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return callsOf(definitions, functions), nil
}

// callsOf returns, for each view definition, the functions it calls. The
// server writes a call with the function's name quoted and the opening
// parenthesis right after it, qualified by its database or not.
func callsOf(definitions map[string]string, functions []string) map[string][]string {
	calls := map[string][]string{}
	for view, definition := range definitions {
		for _, function := range functions {
			if strings.Contains(definition, quoteIdent(function)+"(") {
				calls[view] = append(calls[view], function)
			}
		}
		slices.Sort(calls[view])
	}
	if len(calls) == 0 {
		return nil
	}
	return calls
}

var integerType = regexp.MustCompile(`(?i)^(tiny|small|medium|big)?int(eger)?\b`)

// isInteger reports whether a column type, as the server writes it, is an
// integer type.
func isInteger(columnType string) bool { return integerType.MatchString(columnType) }

package mariadb

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
)

// Facts is what the planner needs to know about a source beyond its
// inventory, gathered by Session.Facts for one spec. The zero value is a
// source about which nothing more is known: nothing is split, and nothing
// is warned about.
type Facts struct {
	// Ranges are the lowest and highest primary key of each table the spec
	// splits into chunks, by the table's Object.String.
	Ranges map[string]enginekit.KeyRange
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
	// Sequences are the source's sequences, which it lists as tables, and
	// Versioned its tables that keep the history of their rows.
	Sequences, Versioned map[string]bool
	// Counters are the next AUTO_INCREMENT values, for a move that replaces
	// rows.
	Counters map[string]uint64
	// Views are all of the source's views, for a move of routines or events.
	// A dump of those reads every table and view unless it is told not to, and
	// one of them may no longer work.
	Views []string
	// NamesSequences is whether a column takes its values from a sequence.
	NamesSequences bool
}

// order puts sequences before tables.
func (f Facts) order(table engine.Table) int {
	if f.Sequences[table.Name] {
		return 0
	}
	return 1
}

// chunkKey is the column a table may be split into key ranges by. Rows that
// are appended are not split: chunks are committed one by one, and what a
// failure leaves of them cannot be told from the rows that were there.
func chunkKey(spec engine.Spec, work engine.TableWork) (string, bool) {
	if spec.Content == engine.ContentDataAppend {
		return "", false
	}
	return enginekit.ChunkKey(spec, work, isInteger)
}

// Facts gathers what planning spec needs: the key ranges of the tables it
// splits, the functions called by views that move without routines, and,
// for a move of rows only, which tables have triggers. It refuses routines
// whose code the user may not read (engine.ErrCodeHidden).
func (s *session) Facts(ctx context.Context, spec engine.Spec) (engine.Facts, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	defer func() { _ = conn.Close() }()

	facts := Facts{}
	if len(spec.Routines) > 0 {
		if err := s.readableCode(ctx, conn); err != nil {
			return nil, err
		}
	}
	if len(spec.Routines)+len(spec.Events) > 0 {
		err := each(ctx, conn, "listing views", `
			SELECT TABLE_NAME FROM information_schema.TABLES
			WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'VIEW' ORDER BY TABLE_NAME`, func(rows *sql.Rows) error {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			facts.Views = append(facts.Views, name)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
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
					facts.Ranges = map[string]enginekit.KeyRange{}
				}
				facts.Ranges[work.Table.String()] = enginekit.KeyRange{Low: low.Int64, High: high.Int64}
			}
		}
	}

	if len(spec.Tables) > 0 {
		if err := facts.tables(ctx, conn, spec); err != nil {
			return nil, err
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

// tables gathers what is unlike among the source's tables.
func (f *Facts) tables(ctx context.Context, conn *sql.Conn, spec engine.Spec) error {
	f.Sequences, f.Versioned, f.Counters = map[string]bool{}, map[string]bool{}, map[string]uint64{}
	err := each(ctx, conn, "listing kinds of table", `
		SELECT TABLE_NAME, TABLE_TYPE, COALESCE(AUTO_INCREMENT, 0) FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE() AND (AUTO_INCREMENT IS NOT NULL OR TABLE_TYPE IN ('SEQUENCE', 'SYSTEM VERSIONED'))`, func(rows *sql.Rows) error {
		var name, kind string
		var counter uint64
		if err := rows.Scan(&name, &kind, &counter); err != nil {
			return err
		}
		switch kind {
		case "SEQUENCE":
			f.Sequences[name] = true
		case "SYSTEM VERSIONED":
			f.Versioned[name] = true
		}
		if counter > 0 && spec.Content == engine.ContentDataReplace {
			f.Counters[name] = counter
		}
		return nil
	})
	if err != nil || !spec.Content.Structure() {
		return err
	}
	return each(ctx, conn, "looking for columns that use sequences", `
		SELECT EXISTS (SELECT 1 FROM information_schema.COLUMNS
			WHERE TABLE_SCHEMA = DATABASE() AND COLUMN_DEFAULT REGEXP '(next|last|set)val\\(')`, func(rows *sql.Rows) error {
		return rows.Scan(&f.NamesSequences)
	})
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

var floatType = regexp.MustCompile(`(?i)^float\b`)

// isFloat reports whether a column type is the one of four bytes.
func isFloat(columnType string) bool { return floatType.MatchString(columnType) }

// isInteger reports whether a column type, as the server writes it, is an
// integer type.
func isInteger(columnType string) bool { return integerType.MatchString(columnType) }

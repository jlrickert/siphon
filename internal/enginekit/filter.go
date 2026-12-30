package enginekit

import (
	"strconv"
	"strings"
	"time"

	"github.com/jlrickert/siphon/engine"
)

// FilterSyntax is what differs between engines in how a row filter is
// written.
type FilterSyntax struct {
	// QuoteIdent quotes a column's name.
	QuoteIdent func(name string) string
	// IsInteger reports whether a column of this type holds whole numbers.
	// A time column that does is compared with seconds since 1970.
	IsInteger func(columnType string) bool
	// TimeLiteral writes a point in time for comparing with any other
	// column.
	TimeLiteral func(t time.Time) string
}

// Render writes a row filter for a table as SQL: the conditions a row must
// meet, to be joined with AND, and what follows them to keep only the last
// Limit rows (" ORDER BY … DESC LIMIT n", or nothing). bounds, when not
// empty, is one more condition: a chunk's key range.
//
// The last rows are those by the time column when the filter has one, and
// otherwise by primary key.
func Render(f engine.RowFilter, table engine.Table, bounds string, syntax FilterSyntax) (conditions []string, tail string) {
	if f.Where != "" {
		conditions = append(conditions, "("+f.Where+")")
	}
	if f.TimeColumn != "" {
		column, _ := table.Column(f.TimeColumn)
		literal := syntax.TimeLiteral
		if syntax.IsInteger != nil && syntax.IsInteger(column.Type) {
			literal = func(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }
		}
		if !f.Since.IsZero() {
			conditions = append(conditions, syntax.QuoteIdent(f.TimeColumn)+" >= "+literal(f.Since))
		}
		if !f.Until.IsZero() {
			conditions = append(conditions, syntax.QuoteIdent(f.TimeColumn)+" < "+literal(f.Until))
		}
	}
	if bounds != "" {
		conditions = append(conditions, bounds)
	}
	if f.Limit <= 0 {
		return conditions, ""
	}

	order := table.PrimaryKey
	if f.TimeColumn != "" {
		order = []string{f.TimeColumn}
	}
	if len(order) > 0 {
		terms := make([]string, len(order))
		for i, column := range order {
			terms[i] = syntax.QuoteIdent(column) + " DESC"
		}
		tail = " ORDER BY " + strings.Join(terms, ", ")
	}
	return conditions, tail + " LIMIT " + strconv.Itoa(f.Limit)
}

// SelectTail is Render as what follows the table in a SELECT: a WHERE when
// there are conditions, then the order and limit. It is empty when every row
// is kept.
func SelectTail(f engine.RowFilter, table engine.Table, bounds string, syntax FilterSyntax) string {
	conditions, tail := Render(f, table, bounds, syntax)
	if len(conditions) > 0 {
		tail = " WHERE " + strings.Join(conditions, " AND ") + tail
	}
	return tail
}

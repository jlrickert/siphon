package enginekit

import (
	"errors"
	"fmt"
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
	// Quotes are the characters a string or a name is quoted with.
	Quotes string
	// Refused are characters a condition may not hold outside quotes, as
	// they start a comment, or a quote of another kind.
	Refused string
}

// CheckFilters refuses a spec with a condition that would not stay in the
// parentheses Render puts it in. A condition is SQL that whoever asks for the
// move writes, and it goes to a client program as part of a statement, whose
// rest it could otherwise replace.
func CheckFilters(spec engine.Spec, syntax FilterSyntax) error {
	for _, work := range spec.Tables {
		if err := checkCondition(work.Filter.Where, syntax); err != nil {
			return fmt.Errorf("%w for table %s: %w", engine.ErrInvalidFilter, work.Table.Object, err)
		}
	}
	return nil
}

// checkCondition reads a condition far enough to tell what is quoted. Where
// servers differ in how they read it, or one's settings decide, it is
// refused.
func checkCondition(where string, syntax FilterSyntax) error {
	depth := 0
	for i := 0; i < len(where); i++ {
		c := where[i]
		switch {
		case strings.IndexByte(syntax.Quotes, c) >= 0:
			end := i + 1
			for ; end < len(where); end++ {
				if where[end] != c {
					continue
				}
				if where[end-1] == '\\' && end-1 > i {
					return fmt.Errorf("a backslash before a quote may or may not escape it; write a quote in %c%c twice", c, c)
				}
				if end+1 == len(where) || where[end+1] != c {
					break
				}
				end++
			}
			if end == len(where) {
				return fmt.Errorf("a %c is not closed", c)
			}
			i = end
		case c == '(':
			depth++
		case c == ')':
			if depth--; depth < 0 {
				return errors.New("a ) closes nothing")
			}
		case c == ';' || strings.IndexByte(syntax.Refused, c) >= 0:
			return fmt.Errorf("it may not hold a %c outside quotes", c)
		case strings.HasPrefix(where[i:], "--"), strings.HasPrefix(where[i:], "/*"):
			return errors.New("it may not hold a comment")
		}
	}
	if depth > 0 {
		return errors.New("a ( is not closed")
	}
	return nil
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

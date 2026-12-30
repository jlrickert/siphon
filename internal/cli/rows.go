package cli

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/ops"
)

// rowFormats are the forms a query's rows are written in, the default first.
var rowFormats = []string{"table", "csv", "json"}

// writeRows writes the rows of r in one of rowFormats.
func writeRows(w io.Writer, form string, r *ops.QueryResult) error {
	switch form {
	case "csv":
		cw := csv.NewWriter(w)
		_ = cw.Write(r.Columns)
		return cw.WriteAll(r.Rows)
	case "json":
		// Columns and rows as arrays, so that the columns keep their order and a
		// name that occurs twice keeps both values.
		out := engine.QueryResult{Columns: r.Columns, Rows: r.Rows, Truncated: r.Truncated, Affected: r.Affected}
		if out.Columns == nil {
			out.Columns = []string{}
		}
		if out.Rows == nil {
			out.Rows = [][]string{}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	t := newTable(w, cells(r.Columns)...)
	rules := make([]any, len(r.Columns))
	for i, column := range r.Columns {
		rules[i] = strings.Repeat("-", max(utf8.RuneCountInString(column), 1))
	}
	t.row(rules...)
	for _, row := range r.Rows {
		t.row(cells(row)...)
	}
	return t.Flush()
}

// cells keeps what is in values from breaking the table's layout.
func cells(values []string) []any {
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = cellEscaper.Replace(value)
	}
	return out
}

var cellEscaper = strings.NewReplacer("\t", `\t`, "\n", `\n`, "\r", `\r`, "\x1b", `\e`)

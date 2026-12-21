// Package format renders a query's result as a table, CSV or JSON.
package format

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/jlrickert/siphon/engine"
)

// OutputFormat identifies a result output format.
type OutputFormat string

const (
	FormatTable OutputFormat = "table"
	FormatCSV   OutputFormat = "csv"
	FormatJSON  OutputFormat = "json"
)

// Formatter renders a QueryResult to a writer.
type Formatter interface {
	Format(w io.Writer, result *engine.QueryResult) error
}

// NewFormatter returns a Formatter for the given format. The empty format is
// a table.
func NewFormatter(format OutputFormat) (Formatter, error) {
	switch format {
	case FormatTable, "":
		return tableFormatter{}, nil
	case FormatCSV:
		return csvFormatter{}, nil
	case FormatJSON:
		return jsonFormatter{}, nil
	default:
		return nil, fmt.Errorf("unknown output format: %s (table, csv, json)", format)
	}
}

type tableFormatter struct{}

func (tableFormatter) Format(w io.Writer, result *engine.QueryResult) error {
	if len(result.Columns) == 0 {
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, strings.Join(cells(result.Columns), "\t"))
	separators := make([]string, len(result.Columns))
	for i, column := range result.Columns {
		separators[i] = strings.Repeat("-", max(len(column), 1))
	}
	_, _ = fmt.Fprintln(tw, strings.Join(separators, "\t"))
	for _, row := range result.Rows {
		_, _ = fmt.Fprintln(tw, strings.Join(cells(row), "\t"))
	}
	return tw.Flush()
}

// cells keeps tabs and line breaks in values from breaking the table's
// layout.
func cells(values []string) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = cellEscaper.Replace(value)
	}
	return out
}

var cellEscaper = strings.NewReplacer("\t", `\t`, "\n", `\n`, "\r", `\r`)

type csvFormatter struct{}

func (csvFormatter) Format(w io.Writer, result *engine.QueryResult) error {
	cw := csv.NewWriter(w)
	if len(result.Columns) > 0 {
		if err := cw.Write(result.Columns); err != nil {
			return err
		}
	}
	for _, row := range result.Rows {
		if err := cw.Write(row); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// jsonFormatter writes the columns and the rows as arrays, so the columns
// keep their order and a name that occurs twice keeps both values.
type jsonFormatter struct{}

func (jsonFormatter) Format(w io.Writer, result *engine.QueryResult) error {
	out := *result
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

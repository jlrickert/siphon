package format

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func render(t *testing.T, format OutputFormat, result *engine.QueryResult) string {
	t.Helper()
	f, err := NewFormatter(format)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, f.Format(&buf, result))
	return buf.String()
}

func TestTableFormatter_MultipleColumns(t *testing.T) {
	t.Parallel()
	out := render(t, FormatTable, &engine.QueryResult{
		Columns: []string{"id", "name", "email"},
		Rows: [][]string{
			{"1", "Alice", "alice@example.com"},
			{"2", "Bob", "bob@example.com"},
		},
	})
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.Len(t, lines, 4)
	require.Equal(t, "id  name   email", strings.TrimRight(lines[0], " "))
	require.Equal(t, "--  ----   -----", strings.TrimRight(lines[1], " "))
	require.Equal(t, "1   Alice  alice@example.com", lines[2])
}

func TestTableFormatter_ValuesCannotBreakTheLayout(t *testing.T) {
	t.Parallel()
	out := render(t, FormatTable, &engine.QueryResult{Columns: []string{"note"}, Rows: [][]string{{"a\tb\nc"}}})
	require.Equal(t, "note\n----\na\\tb\\nc\n", out)
}

func TestCSVFormatter(t *testing.T) {
	t.Parallel()
	out := render(t, FormatCSV, &engine.QueryResult{
		Columns: []string{"id", "name"},
		Rows:    [][]string{{"1", "Alice"}, {"2", "Bob, Jr."}},
	})
	require.Equal(t, "id,name\n1,Alice\n2,\"Bob, Jr.\"\n", out)
}

func TestJSONFormatter_KeepsColumnOrder(t *testing.T) {
	t.Parallel()
	out := render(t, FormatJSON, &engine.QueryResult{
		Columns: []string{"z", "a", "a"},
		Rows:    [][]string{{"1", "2", engine.NullText}},
	})
	var got struct {
		Columns []string   `json:"columns"`
		Rows    [][]string `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, []string{"z", "a", "a"}, got.Columns)
	require.Equal(t, [][]string{{"1", "2", "NULL"}}, got.Rows)
}

func TestJSONFormatter_Truncated(t *testing.T) {
	t.Parallel()
	out := render(t, FormatJSON, &engine.QueryResult{Columns: []string{"id"}, Rows: [][]string{{"1"}}, Truncated: true})
	require.Contains(t, out, `"truncated": true`)
}

func TestFormatter_EmptyResult(t *testing.T) {
	t.Parallel()
	result := &engine.QueryResult{Columns: []string{"id", "name"}}
	require.Equal(t, "id  name\n--  ----\n", render(t, FormatTable, result))
	require.Equal(t, "id,name\n", render(t, FormatCSV, result))
	require.JSONEq(t, `{"columns":["id","name"],"rows":[]}`, render(t, FormatJSON, result))
}

func TestFormatter_NoColumns(t *testing.T) {
	t.Parallel()
	require.Empty(t, render(t, FormatTable, &engine.QueryResult{}))
	require.Empty(t, render(t, FormatCSV, &engine.QueryResult{}))
	require.JSONEq(t, `{"columns":[],"rows":[]}`, render(t, FormatJSON, &engine.QueryResult{}))
	require.JSONEq(t, `{"columns":[],"rows":[],"affected":3}`, render(t, FormatJSON, &engine.QueryResult{Affected: 3}))
}

func TestFormatter_UnknownFormat(t *testing.T) {
	t.Parallel()
	_, err := NewFormatter("xml")
	require.ErrorContains(t, err, "unknown output format")
	f, err := NewFormatter("")
	require.NoError(t, err)
	require.IsType(t, tableFormatter{}, f)
}

package enginekit_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
	"github.com/stretchr/testify/require"
)

var testSyntax = enginekit.FilterSyntax{
	QuoteIdent:  func(name string) string { return `"` + name + `"` },
	IsInteger:   func(columnType string) bool { return strings.HasPrefix(columnType, "int") },
	TimeLiteral: func(t time.Time) string { return "'" + t.UTC().Format("2006-01-02 15:04:05") + "'" },
}

var (
	orders = engine.Table{
		Object:     engine.Object{Name: "orders"},
		PrimaryKey: []string{"id"},
		Columns:    []engine.Column{{Name: "id", Type: "int"}, {Name: "created_at", Type: "datetime"}, {Name: "day", Type: "integer"}},
	}
	auditLog = engine.Table{Object: engine.Object{Schema: "audit", Name: "log"}}
)

func TestRender(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	conditions, tail := enginekit.Render(engine.RowFilter{}, orders, "", testSyntax)
	require.Empty(t, conditions)
	require.Empty(t, tail)

	conditions, tail = enginekit.Render(engine.RowFilter{Where: "status = 'open' OR 1=1", TimeColumn: "created_at", Since: since, Until: until, Limit: 10}, orders, `"id" < 6`, testSyntax)
	// A raw condition is kept in parentheses, so an OR in it does not leak.
	require.Equal(t, []string{
		"(status = 'open' OR 1=1)",
		`"created_at" >= '2026-11-01 00:00:00'`,
		`"created_at" < '2026-12-01 00:00:00'`,
		`"id" < 6`,
	}, conditions)
	// The last rows are the newest by the time column.
	require.Equal(t, ` ORDER BY "created_at" DESC LIMIT 10`, tail)
}

func TestSelectTail(t *testing.T) {
	t.Parallel()
	until := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	require.Empty(t, enginekit.SelectTail(engine.RowFilter{}, orders, "", testSyntax))
	require.Equal(t, ` WHERE "id" >= 5 AND "id" < 9`, enginekit.SelectTail(engine.RowFilter{}, orders, `"id" >= 5 AND "id" < 9`, testSyntax))
	// An integer time column holds seconds since 1970.
	require.Equal(t, ` WHERE "day" < `+strconv.FormatInt(until.Unix(), 10),
		enginekit.SelectTail(engine.RowFilter{TimeColumn: "day", Until: until}, orders, "", testSyntax))
	// Without a time column the last rows are by primary key.
	require.Equal(t, ` ORDER BY "id" DESC LIMIT 3`, enginekit.SelectTail(engine.RowFilter{Limit: 3}, orders, "", testSyntax))
	// Without either the limit takes whichever rows come.
	require.Equal(t, " LIMIT 3", enginekit.SelectTail(engine.RowFilter{Limit: 3}, auditLog, "", testSyntax))
}

func TestCheckFilters(t *testing.T) {
	t.Parallel()
	syntax := enginekit.FilterSyntax{Quotes: `'"`, Refused: "$"}
	check := func(where string) error {
		return enginekit.CheckFilters(engine.Spec{Tables: []engine.TableWork{{Table: orders}, {Table: auditLog, Filter: engine.RowFilter{Where: where}}}}, syntax)
	}
	for _, where := range []string{
		"", "id > 3 OR (id - 1) IN (1, 2)", "v = ''", "v = '''('", "v = 'it''s -- ; $1 /*'", `"odd "")" = 'a\b'`, `v = '\d'`, "a#>'{b}' = 'x'", "a - -1 / 2 > 0",
	} {
		require.NoError(t, check(where), where)
	}
	for _, where := range []string{
		"true) OR (true", "(true", "v = 'open", "v = 'a''", "true --", "true /* x */", "true; DROP TABLE x", "v = $$'$$ OR ')' = ''",
		`v = 'a\'' )) OR (('`, `v = 'a\'`, "v = 'x' )", `"open`,
	} {
		err := check(where)
		require.ErrorIs(t, err, engine.ErrInvalidFilter, where)
		require.ErrorContains(t, err, "audit.log")
	}
}

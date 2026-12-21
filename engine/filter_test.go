package engine_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

var testSyntax = engine.FilterSyntax{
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

func TestRowFilter_Render(t *testing.T) {
	t.Parallel()
	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	conditions, tail := engine.RowFilter{}.Render(orders, "", testSyntax)
	require.Empty(t, conditions)
	require.Empty(t, tail)

	conditions, tail = engine.RowFilter{Where: "status = 'open' OR 1=1", TimeColumn: "created_at", Since: since, Until: until, Limit: 10}.
		Render(orders, `"id" < 6`, testSyntax)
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

func TestRowFilter_SelectTail(t *testing.T) {
	t.Parallel()
	until := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	require.Empty(t, engine.RowFilter{}.SelectTail(orders, "", testSyntax))
	require.Equal(t, ` WHERE "id" >= 5 AND "id" < 9`, engine.RowFilter{}.SelectTail(orders, `"id" >= 5 AND "id" < 9`, testSyntax))
	// An integer time column holds seconds since 1970.
	require.Equal(t, ` WHERE "day" < `+strconv.FormatInt(until.Unix(), 10),
		engine.RowFilter{TimeColumn: "day", Until: until}.SelectTail(orders, "", testSyntax))
	// Without a time column the last rows are by primary key.
	require.Equal(t, ` ORDER BY "id" DESC LIMIT 3`, engine.RowFilter{Limit: 3}.SelectTail(orders, "", testSyntax))
	// Without either the limit takes whichever rows come.
	require.Equal(t, " LIMIT 3", engine.RowFilter{Limit: 3}.SelectTail(auditLog, "", testSyntax))
}

func TestSplitRange(t *testing.T) {
	t.Parallel()
	require.Equal(t, []string{"`id` < 101", "`id` >= 101 AND `id` < 201", "`id` >= 201"},
		engine.SplitRange("`id`", 1, 300, 300_000, 100_000))
	// Fewer keys than chunks wanted.
	require.Equal(t, []string{"`id` < 6", "`id` >= 6"}, engine.SplitRange("`id`", 5, 6, 1_000_000, 10))
	require.Nil(t, engine.SplitRange("`id`", 7, 7, 1_000_000, 10))
	require.Nil(t, engine.SplitRange("`id`", 1, 1000, 50, 100))
	require.Nil(t, engine.SplitRange("`id`", 1, 1000, 5000, 0))
	require.Nil(t, engine.SplitRange("`id`", 10, 1, 5000, 10))
	// Never more than MaxChunks, and the extremes do not overflow.
	wide := engine.SplitRange("`id`", -1<<62, 1<<62, 1<<40, 1)
	require.Len(t, wide, engine.MaxChunks)
}

func TestExcerpt(t *testing.T) {
	t.Parallel()
	require.Equal(t, "mariadb-dump: Got error: 1045: Access denied", engine.Excerpt("\nmariadb-dump: Got error: 1045: Access denied\n"))

	long := "something failed in " + strings.Repeat("row-data ", 2000) + "at the end"
	got := engine.Excerpt(long)
	require.Less(t, len(got), 1300)
	require.True(t, strings.HasPrefix(got, "something failed in "))
	require.True(t, strings.HasSuffix(got, "at the end"))

	// A cut through a character leaves valid text.
	cut := engine.Excerpt(strings.Repeat("é", 5000))
	require.Equal(t, strings.ToValidUTF8(cut, "?"), cut)
}

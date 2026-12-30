//go:build integration

package mariadb_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// These tests move the app fixture: views on views, a view with invoker
// rights, a trigger that calls a procedure, a procedure that calls a
// function and a procedure, generated columns, a FULLTEXT index, a
// function whose definer exists on neither server, and some forty
// routines.

var appTables = []string{"articles", "audit_log", "authors"}

// definitions returns every routine, view, trigger and event of db's
// database as the server reports it, keyed by kind and name, without its
// definer. The databases of a test have names of their own, so a name
// qualified by its database is written without it.
func definitions(t *testing.T, db *sql.DB, database string) map[string]string {
	t.Helper()
	queries := map[string]string{
		"routine": `SELECT CONCAT(ROUTINE_TYPE, ' ', ROUTINE_NAME), CONCAT_WS(' | ',
				(SELECT GROUP_CONCAT(CONCAT_WS(' ', PARAMETER_MODE, PARAMETER_NAME, DTD_IDENTIFIER) ORDER BY ORDINAL_POSITION)
				   FROM information_schema.PARAMETERS p
				  WHERE p.SPECIFIC_SCHEMA = r.ROUTINE_SCHEMA AND p.SPECIFIC_NAME = r.SPECIFIC_NAME AND p.ORDINAL_POSITION > 0),
				DTD_IDENTIFIER, IS_DETERMINISTIC, SQL_DATA_ACCESS, SECURITY_TYPE, ROUTINE_COMMENT, ROUTINE_DEFINITION)
			FROM information_schema.ROUTINES r WHERE ROUTINE_SCHEMA = DATABASE()`,
		"view": `SELECT TABLE_NAME, CONCAT_WS(' | ', SECURITY_TYPE, CHECK_OPTION, VIEW_DEFINITION)
			FROM information_schema.VIEWS WHERE TABLE_SCHEMA = DATABASE()`,
		"trigger": `SELECT TRIGGER_NAME, CONCAT_WS(' | ', ACTION_TIMING, EVENT_MANIPULATION, EVENT_OBJECT_TABLE, ACTION_ORDER, ACTION_STATEMENT)
			FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = DATABASE()`,
		"event": `SELECT EVENT_NAME, CONCAT_WS(' | ', INTERVAL_VALUE, INTERVAL_FIELD, STATUS, EVENT_COMMENT, EVENT_DEFINITION)
			FROM information_schema.EVENTS WHERE EVENT_SCHEMA = DATABASE()`,
	}
	found := map[string]string{}
	for kind, query := range queries {
		rows, err := db.QueryContext(stacktest.Context(t), query)
		require.NoError(t, err, kind)
		for rows.Next() {
			var name, definition string
			require.NoError(t, rows.Scan(&name, &definition))
			found[kind+" "+name] = strings.ReplaceAll(definition, stacktest.MariaIdent(database)+".", "")
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
	}
	return found
}

// requireAppLikeSource checks that dst's database holds what src's does:
// the same definitions, all owned by the user that loaded them, the same
// columns and indexes, and the same rows.
func requireAppLikeSource(t *testing.T, srcDB, dstDB string) {
	t.Helper()
	src := src.Open(t, "root", stacktest.MariaRoot, srcDB)
	dst := dst.Open(t, "root", stacktest.MariaRoot, dstDB)
	want := definitions(t, src, srcDB)
	require.Greater(t, len(want), 45, "the app fixture is loaded")
	require.Equal(t, want, definitions(t, dst, dstDB))
	require.Zero(t, definersNotSiphon(t, dst, dstDB))

	columns := func(db *sql.DB) []string {
		return stacktest.MariaColumn(t, db, `SELECT CONCAT_WS(' | ', TABLE_NAME, COLUMN_NAME, COLUMN_TYPE, IS_GENERATED, GENERATION_EXPRESSION)
			FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() ORDER BY TABLE_NAME, ORDINAL_POSITION`)
	}
	require.Equal(t, columns(src), columns(dst))
	require.EqualValues(t, 2, queryInt(t, dst, `SELECT COUNT(*) FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'articles' AND IS_GENERATED = 'ALWAYS'`))
	require.EqualValues(t, 2, queryInt(t, dst, `SELECT COUNT(*) FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'articles' AND INDEX_NAME = 'ft_articles' AND INDEX_TYPE = 'FULLTEXT'`))
	require.Positive(t, queryInt(t, dst, "SELECT COUNT(*) FROM articles WHERE MATCH(title, body) AGAINST ('reasons')"))

	// CHECKSUM TABLE cannot compare these: releases sum a table with a
	// virtual column differently.
	for _, table := range appTables {
		want := tableRows(t, src, table)
		require.NotEmpty(t, want, table)
		require.Equal(t, want, tableRows(t, dst, table), table)
	}
}

// tableRows returns every row of a table as text, in key order.
func tableRows(t *testing.T, db *sql.DB, table string) [][]string {
	t.Helper()
	rows, err := db.QueryContext(stacktest.Context(t), "SELECT * FROM "+stacktest.MariaIdent(table)+" ORDER BY 1")
	require.NoError(t, err, table)
	defer func() { _ = rows.Close() }()
	names, err := rows.Columns()
	require.NoError(t, err)
	var found [][]string
	for rows.Next() {
		values := make([]sql.NullString, len(names))
		targets := make([]any, len(names))
		for i := range values {
			targets[i] = &values[i]
		}
		require.NoError(t, rows.Scan(targets...))
		row := make([]string, len(values))
		for i, value := range values {
			row[i] = "NULL"
			if value.Valid {
				row[i] = "'" + value.String + "'"
			}
		}
		found = append(found, row)
	}
	require.NoError(t, rows.Err())
	return found
}

func TestTransfer_AppDefinitionsSurvive(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB := src.Database(t, "src", "app")
	dstDB := dst.Database(t, "dst")

	result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: src.Target(srcDB),
		To: siphon.ToDatabase{Target: dst.Target(dstDB)}, Jobs: 4})
	stacktest.RequireDone(t, result, err)
	requireAppLikeSource(t, srcDB, dstDB)

	// The objects work: the trigger calls a procedure, and publishing calls
	// a function and a procedure.
	db := dst.Open(t, stacktest.User, stacktest.Password, dstDB)
	before := queryInt(t, db, "SELECT COUNT(*) FROM audit_log")
	stacktest.Exec(t, db, "CALL publish_article(3)", "UPDATE articles SET title = 'A new title' WHERE id = 4")
	require.Equal(t, before+2, queryInt(t, db, "SELECT COUNT(*) FROM audit_log"))
	require.EqualValues(t, 12, queryInt(t, db, "SELECT COUNT(*) FROM author_stats"))
	require.Equal(t, []string{"A new title"}, stacktest.MariaColumn(t, db, "SELECT article_title(4)"))
}

// Moving tables, then routines and events, then views and triggers ends
// where a whole move does.
func TestTransfer_AppInSeparateSteps(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB := src.Database(t, "src", "app")
	dstDB := dst.Database(t, "dst")
	from, to := src.Target(srcDB), dst.Target(dstDB)

	for _, selection := range []siphon.Selection{
		siphon.Objects{Tables: []string{"/./"}, Views: siphon.IncludeNo, Triggers: siphon.IncludeNo},
		siphon.Only{Kinds: []siphon.ObjectKind{siphon.KindRoutines, siphon.KindEvents}},
		siphon.Only{Kinds: []siphon.ObjectKind{siphon.KindViews, siphon.KindTriggers}},
	} {
		result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to}, Selection: selection})
		stacktest.RequireDone(t, result, err)
	}
	requireAppLikeSource(t, srcDB, dstDB)
}

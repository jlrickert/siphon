//go:build integration

package mariadb_test

import (
	"database/sql"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// These tests run in the stack's tools container, from maria-src (the
// newest release) to maria-dst (an older one), in databases of their own:
//
//	stack/stack.sh run go test -race -tags integration -count=1 ./engine/mariadb/...
var src, dst = stacktest.MariaSource, stacktest.MariaDestination

func newClient(t *testing.T) *siphon.Client {
	t.Helper()
	return stacktest.Client(t, mariadb.New())
}

func queryInt(t *testing.T, db *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var n sql.NullInt64
	require.NoError(t, db.QueryRowContext(stacktest.Context(t), query, args...).Scan(&n), query)
	return n.Int64
}

// rows returns every row of a table, as the library reads them.
func rows(t *testing.T, client *siphon.Client, on engine.Target, table string) [][]string {
	t.Helper()
	result, err := client.Query(stacktest.Context(t), siphon.QueryRequest{On: on, SQL: "SELECT * FROM " + stacktest.MariaIdent(table) + " ORDER BY 1"})
	require.NoError(t, err, table)
	return result.Rows
}

// checksums are the server's checksums of tables in database.
func checksums(t *testing.T, db *sql.DB, database string, tables ...string) map[string]int64 {
	t.Helper()
	sums := map[string]int64{}
	for _, table := range tables {
		var name string
		var sum sql.NullInt64
		require.NoError(t, db.QueryRowContext(stacktest.Context(t), "CHECKSUM TABLE "+stacktest.MariaIdent(database)+"."+stacktest.MariaIdent(table)).Scan(&name, &sum))
		require.True(t, sum.Valid, "table %s is missing", table)
		sums[table] = sum.Int64
	}
	return sums
}

// transfer runs req and requires every step done.
func transfer(t *testing.T, client *siphon.Client, req siphon.TransferRequest) *siphon.TransferResult {
	t.Helper()
	result, err := stacktest.Transfer(t, client, req)
	stacktest.RequireDone(t, result, err)
	return result
}

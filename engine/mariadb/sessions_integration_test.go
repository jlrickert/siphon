//go:build integration

package mariadb_test

import (
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// Through sessions that are logged in already, the tools get no password
// and no TLS, and whoever they say they are is the session's user.
func TestTransfer_ThroughSessions(t *testing.T) {
	t.Parallel()
	ctx := stacktest.Context(t)
	client := stacktest.ClientOn(t, stacktest.Runtime(t), mariadb.New(), &stacktest.Sessions{})
	srcDB, dstDB, newDB := src.Database(t, "src", "shop", "objects"), dst.Database(t, "dst"), dst.Reserve(t, "new")
	from, to := src.Target(srcDB), dst.Target(dstDB)
	want := checksums(t, src.Root(t), srcDB, shopTables...)

	result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to}, Jobs: 4,
		Read: engine.PerTable{ChunkRows: 300}})
	stacktest.RequireDone(t, result, err)
	require.Equal(t, want, checksums(t, dst.Root(t), dstDB, shopTables...))
	require.Zero(t, definersNotSiphon(t, dst.Root(t), dstDB))

	// A database that is missing is known by the server's refusal, and made
	// through a session on the server.
	missing := siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: dst.Target(newDB)}, Read: engine.Snapshot{}}
	_, err = client.PrepareTransfer(ctx, missing)
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	missing.To = siphon.ToDatabase{Target: dst.Target(newDB), CreateDatabase: true}
	result, err = stacktest.Transfer(t, client, missing)
	stacktest.RequireDone(t, result, err)
	require.Equal(t, want, checksums(t, dst.Root(t), newDB, shopTables...))

	got, err := client.Query(ctx, siphon.QueryRequest{On: to, SQL: "SELECT CURRENT_USER(), DATABASE()", ReadOnly: true})
	require.NoError(t, err)
	require.Equal(t, []string{"siphon@%", dstDB}, got.Rows[0])
	inspection, err := client.Inspect(ctx, dst.Target(""))
	require.NoError(t, err)
	require.NotEmpty(t, inspection.Databases)
}

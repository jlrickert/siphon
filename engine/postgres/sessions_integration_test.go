//go:build integration

package postgres_test

import (
	"strings"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/postgres"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// Through sessions that are logged in already, the tools get no password
// file, and sockets by the name PostgreSQL's clients look for.
func TestTransfer_ThroughSessions(t *testing.T) {
	t.Parallel()
	ctx := stacktest.Context(t)
	src, dst := newDatabase(t, pgSrc, "src", "shop", "objects"), newDatabase(t, pgDst, "dst")
	created := pgDst.Target(pgDst.Reserve(t, "new"))
	sessions := &stacktest.Sessions{}
	client := stacktest.ClientOn(t, stacktest.Runtime(t), postgres.New(), sessions)

	inspection, err := client.Inspect(ctx, src)
	require.NoError(t, err)
	require.Len(t, inspection.Inventory.Tables, 4)

	req := siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Jobs: 4, Read: engine.PerTable{ChunkRows: 200}}
	job, err := client.PrepareTransfer(ctx, req)
	require.NoError(t, err)
	for _, step := range job.Steps {
		require.NotContains(t, strings.Join(step.Dump.Env, " "), "PGPASSFILE", step.Phase)
	}
	require.NoError(t, job.Close())
	transfer(t, client, req)
	requireSame(t, src, dst, shopAndMore[:4]...)

	// A database that is missing is known by the server's refusal, and made
	// through a session on the server.
	req.To = siphon.ToDatabase{Target: created}
	_, err = client.PrepareTransfer(ctx, req)
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	req.To = siphon.ToDatabase{Target: created, CreateDatabase: true}
	transfer(t, client, req)
	requireSame(t, src, created, shopAndMore[:4]...)

	served := 0
	for _, need := range sessions.Needs() {
		if need.Tools {
			require.Equal(t, ".s.PGSQL.5432", need.ToolSocket)
			served++
		}
	}
	require.Positive(t, served)
}

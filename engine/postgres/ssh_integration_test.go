//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// Into a database made behind the SSH host, and back out of it, the large
// table in chunks each way.
func TestTransfer_ThroughSSH(t *testing.T) {
	t.Parallel()
	src, dst := newDatabase(t, pgSrc, "src", "shop", "large"), newDatabase(t, pgDst, "dst")
	client := newClient(t)
	remote := stacktest.Postgres{Host: "localhost"}.Target(conformance.Name(t, "far"))
	remote.Via = stacktest.Remote(t)
	drop := func() error { return client.DropDatabase(context.Background(), remote) }
	if err := drop(); err != nil {
		require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	}
	t.Cleanup(func() { require.NoError(t, drop()) })

	read := engine.PerTable{ChunkRows: 50_000}
	result := transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: remote, CreateDatabase: true}, Read: read, Jobs: 4})
	require.Contains(t, stacktest.Codes(result.Notices), siphon.NoticeCreatedDatabase)
	result = transfer(t, client, siphon.TransferRequest{From: remote, To: siphon.ToDatabase{Target: dst}, Read: read, Jobs: 4})
	chunks := 0
	for _, step := range result.Steps {
		if step.Covers.Table.Name == "events" && step.Chunk > 0 {
			chunks++
		}
	}
	require.Greater(t, chunks, 1)
	requireSame(t, src, dst, "customers", "orders", "order_items", "events")
}

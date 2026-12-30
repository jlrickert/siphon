//go:build integration

package mariadb_test

import (
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/ssh"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// Into a database behind the SSH host, and back out of it.
func TestTransfer_ThroughSSH(t *testing.T) {
	t.Parallel()
	ctx := stacktest.Context(t)
	hop, err := ssh.Open(ctx, stacktest.Runtime(t), stacktest.Remote(t), engine.Address{Host: "localhost", Port: 3306}, ssh.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = hop.Close() })
	remote := stacktest.Maria{Host: "localhost", Dial: hop.Dial}
	behind := remote.Target(remote.Database(t, "hop"))
	behind.Via = stacktest.Remote(t)

	client := newClient(t)
	srcDB, dstDB := src.Database(t, "src", "shop"), dst.Database(t, "dst")
	result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: src.Target(srcDB),
		To: siphon.ToDatabase{Target: behind}, Jobs: 4, Read: engine.PerTable{ChunkRows: 300}})
	stacktest.RequireDone(t, result, err)
	result, err = stacktest.Transfer(t, client, siphon.TransferRequest{From: behind, To: siphon.ToDatabase{Target: dst.Target(dstDB)}, Jobs: 4})
	stacktest.RequireDone(t, result, err)
	require.Equal(t, checksums(t, src.Root(t), srcDB, shopTables...), checksums(t, dst.Root(t), dstDB, shopTables...))

	ping, err := client.Ping(ctx, behind)
	require.NoError(t, err)
	require.Equal(t, "siphon-remote", ping.Via)
}

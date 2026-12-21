package cli_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jlrickert/siphon/cli"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/ops"
	"github.com/stretchr/testify/require"
)

// noTools is a machine without the engines' client programs: a run can be
// planned, and fails when it starts.
var noTools = cli.WithOps(func(o *ops.Options) {
	o.LookPath = func(name string) (string, error) {
		return "", errors.New(name + ": not found")
	}
})

// A run that fails never says on standard output that it was done, whether
// a step failed or not: the error is all there is, on standard error.
func TestFailedRun_SaysNoDoneLine(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())
	_, _, err := h.run("backup", "create", "--from", "dev:shop", "--name", "kept")
	require.NoError(t, err)
	h.server.Put("restored", fakeengine.NewDB())

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	runs := map[string][]string{
		"backup":   {"backup", "create", "--from", "dev:shop", "--name", "failed"},
		"transfer": {"transfer", "--from", "dev:shop", "--to", "dst:copy", "--create-database"},
		"restore":  {"restore", "--from", "kept", "--to", "dst:restored"},
	}
	for name, args := range runs {
		t.Run(name+"/no tools", func(t *testing.T) {
			out, stderr, err := h.runWith("", []cli.Option{noTools}, args...)
			require.Error(t, err)
			require.Empty(t, out)
			require.Contains(t, stderr, "Error:")

			out, _, err = h.runWith("", []cli.Option{noTools}, append(args, "--json")...)
			require.Error(t, err)
			env := readEnvelope(t, out)
			require.False(t, env.OK)
			require.NotNil(t, env.Error)
		})
		t.Run(name+"/cancelled", func(t *testing.T) {
			out, stderr, err := runContext(cancelled, t, h.sb, "", []cli.Option{fakeOps}, args...)
			require.Error(t, err)
			require.Empty(t, out)
			require.Contains(t, stderr, "Error:")
		})
	}
	_, ok := h.server.Get("copy")
	require.False(t, ok, "no transfer ran")
	db, ok := h.server.Get("restored")
	require.True(t, ok)
	require.NotContains(t, db.Tables, "orders", "no restore ran")
}

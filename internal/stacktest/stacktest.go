//go:build integration

// Package stacktest is what the tests on the development stack share: how
// its servers are reached, and databases of a test's own on them. The tests
// run in the stack's tools container (stack/stack.sh run).
//
// A test makes the databases it writes to, named after it
// (conformance.Name), and they are dropped when it ends. The shop that
// `mise run seed` loads is only read.
package stacktest

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/stretchr/testify/require"
)

// User and Password are the login every server of the stack has. They are
// the stack's own, and open nothing else.
const (
	User     = "siphon"
	Password = "siphonpass"
)

// Context is bounded, so that a program that hangs fails its test.
func Context(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// cleanupContext is for what a test does when it ends, when its own context
// is over.
func cleanupContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Minute)
}

// Fixture is the path of a file of fixtures/ENGINE.
func Fixture(t *testing.T, engine, name string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(file), "..", "..", "fixtures", engine, name+".sql")
}

// Target is a database of a server of the stack, or the server itself when
// database is empty, with the password as configuration gives it.
func Target(kind engine.Kind, host, database string) engine.Target {
	return engine.Target{
		Name: host, Kind: kind, Address: engine.Address{Host: host},
		User: User, Database: database, Credential: engine.Password{Value: Password},
	}
}

// State is where the stack keeps what is not a database's: the hop's keys
// and its ssh configuration among it.
func State(t *testing.T) string {
	t.Helper()
	state := os.Getenv("SIPHON_STACK_STATE")
	if state == "" {
		t.Skip("SIPHON_STACK_STATE is not set: run in the stack's tools container")
	}
	return state
}

// Remote is the route to the stack's SSH host, which forwards to a MariaDB
// and a PostgreSQL on its own localhost, reached no other way.
func Remote(t *testing.T) engine.SSHRoute {
	t.Helper()
	return engine.SSHRoute{Host: "siphon-remote", ConfigFile: filepath.Join(State(t), "ssh", "config")}
}

// Runtime is a runtime on the machine's files, with the PATH and an empty
// home, so nothing but what a test names is used to log in.
func Runtime(t *testing.T) *toolkit.Runtime {
	t.Helper()
	rt, err := toolkit.NewTestRuntime("", t.TempDir(), "root")
	require.NoError(t, err)
	require.NoError(t, rt.Set("PATH", os.Getenv("PATH")))
	return rt
}

// Client is a client with one engine, on connect.Direct.
func Client(t *testing.T, e engine.Engine) *siphon.Client {
	t.Helper()
	rt := Runtime(t)
	return ClientOn(t, rt, e, connect.Direct(rt))
}

// ClientOn is a client with one engine, on a connector of the test's.
func ClientOn(t *testing.T, rt *toolkit.Runtime, e engine.Engine, connector engine.Connector) *siphon.Client {
	t.Helper()
	client, err := siphon.New(siphon.Options{
		Runtime: rt, Engines: []engine.Engine{e}, Connector: connector, LookPath: exec.LookPath, Identities: conformance.Identities,
	})
	require.NoError(t, err)
	return client
}

// Transfer prepares and runs req.
func Transfer(t *testing.T, client *siphon.Client, req siphon.TransferRequest) (*siphon.TransferResult, error) {
	t.Helper()
	job, err := client.PrepareTransfer(Context(t), req)
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	return job.Run(Context(t), nil)
}

// RequireDone requires a transfer to have done every one of its steps.
func RequireDone(t *testing.T, result *siphon.TransferResult, err error) {
	t.Helper()
	require.NoError(t, err)
	require.NotEmpty(t, result.Steps)
	for _, step := range result.Steps {
		require.Equal(t, engine.StatusDone, step.Status, "%s: %v", engine.StepName(step.Phase, step.Covers, step.Chunk), step.Err)
	}
}

// Codes are the codes of notices.
func Codes(notices []engine.Notice) []string {
	codes := []string{}
	for _, n := range notices {
		codes = append(codes, n.Code)
	}
	return codes
}

// Forge writes a backup with sql as its one file, as somebody else could, and
// returns its directory. cleanup is what its manifest has a restore do when
// that did not load.
func Forge(t *testing.T, kind engine.Kind, sql, cleanup string) string {
	t.Helper()
	rt, dir := Runtime(t), filepath.Join(t.TempDir(), "backup")
	require.NoError(t, archive.Create(rt, dir))
	table := engine.Object{Name: "a"}
	w, err := archive.CreateUnit(rt, dir, 1, archive.Unit{Phase: "schema", Covers: engine.Coverage{Kind: engine.CoverTable, Table: table}, Cleanup: cleanup}, archive.None)
	require.NoError(t, err)
	_, err = io.WriteString(w, sql)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, archive.WriteManifest(rt, dir, &archive.Manifest{
		Format: archive.FormatVersion, Engine: kind, Database: "a", Compression: archive.None, Tables: []engine.Object{table}, Units: []archive.Unit{w.Entry()},
	}))
	return dir
}

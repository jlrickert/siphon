package ops_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/config"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/ops"
	"github.com/stretchr/testify/require"
)

// The fake engine's tools are this test binary, run again.
func TestMain(m *testing.M) {
	fakeengine.RunToolIfAsked()
	os.Exit(m.Run())
}

const password = "hunter2-fake"

// As makes a fake engine pass for a kind the configuration knows: config
// reads only the engines siphon has, and ops is tested through it.
type as struct {
	engine.Engine
	kind engine.Kind
}

func (a as) Kind() engine.Kind { return a.kind }

// Engines are the fake server as MariaDB and the fake file engine as
// SQLite.
func Engines() []engine.Engine {
	return []engine.Engine{
		as{fakeengine.New(fakeengine.Options{}), engine.MariaDB},
		as{fakeengine.New(fakeengine.Options{Files: true}), engine.SQLite},
	}
}

// harness is ops over a fake server and a configuration in a sandbox.
type harness struct {
	t      *testing.T
	sb     *sandbox.Sandbox
	rt     *toolkit.Runtime
	ops    *ops.Ops
	server *fakeengine.Server
	svc    *config.Service
}

var testNow = time.Date(2026, 12, 21, 10, 30, 15, 0, time.UTC)

func newHarness(t *testing.T, opts ...func(*ops.Options)) *harness {
	t.Helper()
	sb := sandbox.NewSandbox(t, nil, sandbox.WithClock(testNow))
	rt := sb.Runtime()
	server, err := fakeengine.StartServer(fakeengine.ServerOptions{Password: password, Version: "fake 9.9"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	wd, err := rt.Getwd()
	require.NoError(t, err)
	svc, err := config.NewService(rt, wd)
	require.NoError(t, err)
	options := ops.Options{Runtime: rt, Config: svc, Engines: Engines(), LookPath: fakeengine.LookPath}
	for _, opt := range opts {
		opt(&options)
	}
	o, err := ops.New(options)
	require.NoError(t, err)
	h := &harness{t: t, sb: sb, rt: rt, ops: o, server: server, svc: svc}
	return h
}

// config writes the user's configuration: the connections the tests use,
// then extra.
func (h *harness) config(extra string) {
	h.t.Helper()
	addr := h.server.Address()
	cfg := fmt.Sprintf(`default_connection: dev
connections:
  dev:
    engine: mariadb
    host: %[1]s
    port: %[2]d
    user: app
    password: %[3]s
  dst:
    engine: mariadb
    host: %[1]s
    port: %[2]d
    user: app
    password_env: DST_PASSWORD
  ro:
    engine: mariadb
    host: %[1]s
    port: %[2]d
    user: app
    password: %[3]s
    readonly: true
  noport:
    engine: mariadb
    host: db.example
    user: app
  file:
    engine: sqlite
    path: data/app.db
`, addr.Host, addr.Port, password)
	require.NoError(h.t, h.rt.Set("DST_PASSWORD", password))
	h.write(h.svc.Paths.UserConfig(), cfg+extra)
}

func (h *harness) write(path, data string) {
	h.t.Helper()
	require.NoError(h.t, h.rt.Mkdir(filepath.Dir(path), 0o755, true))
	require.NoError(h.t, h.rt.WriteFile(path, []byte(data), 0o600))
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return c
}

// writes is a call that may write; reads one that may not.
var (
	writes = ops.Invocation{CommandLine: "siphon test", AllowWrites: true}
	reads  = ops.Invocation{CommandLine: "siphon test"}
)

func requireCode(t *testing.T, err error, code ops.Code) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, code, ops.CodeOf(err), "error: %v", err)
	var opErr *ops.Error
	require.ErrorAs(t, err, &opErr)
}

func rowsOf(t *testing.T, s *fakeengine.Server, database, table string) int {
	t.Helper()
	db, ok := s.Get(database)
	require.True(t, ok, "no database %s", database)
	tb, ok := db.Tables[table]
	require.True(t, ok, "no table %s in %s", table, database)
	return len(tb.Rows)
}

func contains(list []string, s string) bool {
	for _, item := range list {
		if strings.Contains(item, s) {
			return true
		}
	}
	return false
}

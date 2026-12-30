// Package opstest is what the tests of ops and of the command line share: a
// sandbox with a configuration in it, whose connections are to a fake server
// that passes for MariaDB, and a fake file engine that passes for SQLite.
package opstest

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/config"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/internal/ops"
	"github.com/stretchr/testify/require"
)

// Password is the fake server's.
const Password = "hunter2-fake"

// Now is what the harness's clock says.
var Now = time.Date(2026, 12, 21, 10, 30, 15, 0, time.UTC)

// as makes a fake engine pass for a kind the configuration knows.
type as struct {
	engine.Engine
	kind engine.Kind
}

func (a as) Kind() engine.Kind { return a.kind }

// UseFakes gives ops the fake engines and their tools, which are the test
// binary run again: its TestMain calls fakeengine.RunToolIfAsked first.
func UseFakes(o *ops.Options) {
	o.Engines = []engine.Engine{
		as{fakeengine.New(fakeengine.Options{}), engine.MariaDB},
		as{fakeengine.New(fakeengine.Options{Files: true}), engine.SQLite},
	}
	o.LookPath = fakeengine.LookPath
}

// Harness is a fake server, and a sandbox whose configuration names it.
type Harness struct {
	t       testing.TB
	Runtime *toolkit.Runtime
	Sandbox *sandbox.Sandbox
	Server  *fakeengine.Server
	Paths   *config.Paths
}

// New makes a harness, with Configure's connections.
func New(t *testing.T) *Harness {
	t.Helper()
	sb := sandbox.NewSandbox(t, nil, sandbox.WithClock(Now))
	server, err := fakeengine.StartServer(fakeengine.ServerOptions{Password: Password, Version: "fake 9.9"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	wd, err := sb.Runtime().Getwd()
	require.NoError(t, err)
	paths, err := config.NewPaths(sb.Runtime(), wd)
	require.NoError(t, err)
	h := &Harness{t: t, Runtime: sb.Runtime(), Sandbox: sb, Server: server, Paths: paths}
	h.Configure("")
	return h
}

// Configure writes the user's configuration: dev (the default), dst and ro are
// the fake server, ro readonly; noport is a server that is not there; file is a
// database file. extra goes after them.
func (h *Harness) Configure(extra string) {
	h.t.Helper()
	addr := h.Server.Address()
	server := fmt.Sprintf("engine: mariadb, host: %s, port: %d, user: app", addr.Host, addr.Port)
	h.Write(h.Paths.UserConfig(), fmt.Sprintf(`default_connection: dev
connections:
  dev: {%[1]s, password: %[2]s}
  dst: {%[1]s, password_env: DST_PASSWORD}
  ro: {%[1]s, password: %[2]s, readonly: true}
  noport: {engine: mariadb, host: db.invalid, user: app}
  file: {engine: sqlite, path: data/app.db}
`, server, Password)+extra)
	require.NoError(h.t, h.Runtime.Set("DST_PASSWORD", Password))
}

// Write writes a file, and the directory it is in.
func (h *Harness) Write(path, data string) {
	h.t.Helper()
	require.NoError(h.t, h.Runtime.Mkdir(filepath.Dir(path), 0o755, true))
	require.NoError(h.t, h.Runtime.WriteFile(path, []byte(data), 0o600))
}

// Read reads a file.
func (h *Harness) Read(path string) string {
	h.t.Helper()
	data, err := h.Runtime.ReadFile(path)
	require.NoError(h.t, err)
	return string(data)
}

// Rows counts the rows of a table on the fake server.
func (h *Harness) Rows(database, table string) int {
	h.t.Helper()
	db, ok := h.Server.Get(database)
	require.True(h.t, ok, "no database %s", database)
	tb, ok := db.Tables[table]
	require.True(h.t, ok, "no table %s in %s", table, database)
	return len(tb.Rows)
}

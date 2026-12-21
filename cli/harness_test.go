package cli_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/cli"
	"github.com/jlrickert/siphon/config"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/ops"
	"github.com/jlrickert/siphon/secret"
	"github.com/stretchr/testify/require"
)

// The fake engine's tools are this test binary, run again.
func TestMain(m *testing.M) {
	fakeengine.RunToolIfAsked()
	os.Exit(m.Run())
}

const password = "hunter2-fake"

var testNow = time.Date(2026, 12, 21, 10, 30, 15, 0, time.UTC)

// as makes a fake engine pass for a kind the configuration knows.
type as struct {
	engine.Engine
	kind engine.Kind
}

func (a as) Kind() engine.Kind { return a.kind }

// fakeOps runs ops on the fake engines, as MariaDB and SQLite, with a
// cheap vault.
var fakeOps = cli.WithOps(func(o *ops.Options) {
	o.Engines = []engine.Engine{
		as{fakeengine.New(fakeengine.Options{}), engine.MariaDB},
		as{fakeengine.New(fakeengine.Options{Files: true}), engine.SQLite},
	}
	o.LookPath = fakeengine.LookPath
	o.VaultParams = secret.Params{Time: 1, Memory: 64, Threads: 1}
})

// harness is the command line over a fake server and a configuration in a
// sandbox.
type harness struct {
	t      *testing.T
	sb     *sandbox.Sandbox
	rt     *toolkit.Runtime
	server *fakeengine.Server
	paths  *config.Paths
}

func newHarness(t *testing.T) *harness {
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
	h := &harness{t: t, sb: sb, rt: rt, server: server, paths: svc.Paths}
	h.config("")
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
  file:
    engine: sqlite
    path: data/app.db
`, addr.Host, addr.Port, password)
	require.NoError(h.t, h.rt.Set("DST_PASSWORD", password))
	path := h.paths.UserConfig()
	require.NoError(h.t, h.rt.Mkdir(filepath.Dir(path), 0o755, true))
	require.NoError(h.t, h.rt.WriteFile(path, []byte(cfg+extra), 0o600))
}

// run runs a command line on the fake engines.
func (h *harness) run(args ...string) (stdout, stderr string, err error) {
	h.t.Helper()
	return runWith(h.t, h.sb, "", []cli.Option{fakeOps}, args...)
}

// runWith runs a command line on the fake engines, with standard input in
// and more options.
func (h *harness) runWith(in string, opts []cli.Option, args ...string) (stdout, stderr string, err error) {
	h.t.Helper()
	return runWith(h.t, h.sb, in, append([]cli.Option{fakeOps}, opts...), args...)
}

// envelope reads a --json result.
type envelope struct {
	Version int             `json:"siphon"`
	Op      string          `json:"op"`
	OK      bool            `json:"ok"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func readEnvelope(t *testing.T, stdout string) envelope {
	t.Helper()
	var env envelope
	require.NoError(t, json.Unmarshal([]byte(stdout), &env), stdout)
	require.Equal(t, ops.EnvelopeVersion, env.Version)
	return env
}

// answers is a person at a terminal who answers each prompt in turn.
type answers struct {
	mu      sync.Mutex
	replies []string
	prompts []string
}

func (a *answers) read(prompt string) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prompts = append(a.prompts, prompt)
	if len(a.replies) == 0 {
		return nil, errors.New("test: nothing more to answer")
	}
	r := a.replies[0]
	a.replies = a.replies[1:]
	return []byte(r), nil
}

func reader(replies ...string) (cli.Option, *answers) {
	a := &answers{replies: replies}
	return cli.WithSecretReader(a.read), a
}

func rowsOf(t *testing.T, s *fakeengine.Server, database, table string) int {
	t.Helper()
	db, ok := s.Get(database)
	require.True(t, ok, "no database %s", database)
	tb, ok := db.Tables[table]
	require.True(t, ok, "no table %s in %s", table, database)
	return len(tb.Rows)
}

// shortDir is a directory for sockets, whose paths must be short.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "siphon-cli-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

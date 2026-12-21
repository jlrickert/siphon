//go:build integration

package cli_test

import (
	"bytes"
	"context"
	"database/sql"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/cli"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/jlrickert/siphon/ops"
	"github.com/jlrickert/siphon/secret"
	"github.com/stretchr/testify/require"
)

// These tests run the command line with the real engines in the stack's
// tools container. They read the seeded shop on maria-src through a
// readonly connection and write only into databases of their own on
// maria-dst, named after the test, made and dropped as root.

const stackPassword = "siphonpass"

// cheapVault keeps a new vault quick to make.
var cheapVault = cli.WithOps(func(o *ops.Options) { o.VaultParams = secret.Params{Time: 1, Memory: 64, Threads: 1} })

// stackDatabase grants the stack's user a database of t's own on
// maria-dst that does not exist yet; it is dropped when t ends.
func stackDatabase(t *testing.T, suffix string) string {
	t.Helper()
	name := conformance.Name(t, suffix)
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = "root", "rootpass", "tcp", net.JoinHostPort("maria-dst", "3306")
	connector, err := mysql.NewConnector(cfg)
	require.NoError(t, err)
	root := sql.OpenDB(connector)
	ident := "`" + strings.ReplaceAll(name, "`", "``") + "`"
	drop := func() { _, _ = root.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+ident) }
	drop()
	_, err = root.ExecContext(context.Background(), "GRANT ALL ON "+ident+".* TO 'siphon'@'%'")
	require.NoError(t, err)
	t.Cleanup(func() {
		drop()
		_, _ = root.ExecContext(context.Background(), "REVOKE ALL PRIVILEGES ON "+ident+".* FROM 'siphon'@'%'")
		_ = root.Close()
	})
	return name
}

// stack is a home of the test's own with a configuration of the stack's
// servers, and runtimes on it.
type stack struct {
	t      *testing.T
	home   string
	config string
}

func newStack(t *testing.T) *stack {
	t.Helper()
	home := t.TempDir()
	config := filepath.Join(home, "config.yaml")
	require.NoError(t, os.WriteFile(config, []byte(`connections:
  src:
    engine: mariadb
    host: maria-src
    user: siphon
    password_env: STACK_PASSWORD
    readonly: true
  dst:
    engine: mariadb
    host: maria-dst
    user: siphon
    password_env: STACK_PASSWORD
  vaulted:
    engine: mariadb
    host: maria-dst
    user: siphon
    secret: stack
`), 0o600))
	return &stack{t: t, home: home, config: config}
}

// runtime is a runtime on the machine's files with the stack's home.
func (s *stack) runtime() *toolkit.Runtime {
	rt, err := toolkit.NewTestRuntime("", s.home, "root")
	require.NoError(s.t, err)
	require.NoError(s.t, rt.Set("PATH", os.Getenv("PATH")))
	require.NoError(s.t, rt.Set("STACK_PASSWORD", stackPassword))
	require.NoError(s.t, rt.Set("SIPHON_VAULT", filepath.Join(s.home, "vault")))
	return rt
}

func (s *stack) run(rt *toolkit.Runtime, opts []cli.Option, args ...string) (string, string, error) {
	s.t.Helper()
	var out, errOut bytes.Buffer
	require.NoError(s.t, rt.SetStream(&toolkit.Stream{In: &bytes.Buffer{}, Out: &out, Err: &errOut}))
	err := cli.Run(context.Background(), rt, testBuild, append([]string{"--config", s.config}, args...), append([]cli.Option{cheapVault}, opts...)...)
	return out.String(), errOut.String(), err
}

func TestStack_Commands(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	rt := s.runtime()
	name := stackDatabase(t, "copy")

	out, _, err := s.run(rt, nil, "conn", "test", "src:shop", "dst")
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(out, " ok "))

	out, _, err = s.run(rt, nil, "sql", "src:shop", "SELECT COUNT(*) AS n FROM customers", "--format", "csv")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(out, "n\n"))

	out, _, err = s.run(rt, nil, "transfer", "--from", "src:shop", "--to", "dst:"+name, "--create-database", "-n")
	require.NoError(t, err)
	require.Contains(t, out, "Would copy src into dst.")

	out, stderr, err := s.run(rt, nil, "transfer", "--from", "src:shop", "--to", "dst:"+name, "--create-database")
	require.NoError(t, err, stderr)
	require.Contains(t, out, "Copied src into dst")

	out, _, err = s.run(rt, nil, "backup", "create", "--from", "dst:"+name, "--name", "copy", "--json")
	require.NoError(t, err)
	require.Contains(t, out, `"ok": true`)

	out, _, err = s.run(rt, nil, "backup", "list")
	require.NoError(t, err)
	require.Contains(t, out, "copy")

	out, _, err = s.run(rt, nil, "restore", "--from", "copy", "--to", "dst:"+name, "--json")
	require.Error(t, err)
	require.Contains(t, out, `"code": "not-empty"`)
}

// sayYes is the test's approver.
type sayYes struct {
	mu    sync.Mutex
	asked int
}

func (y *sayYes) Approve(context.Context, broker.Prompt) (bool, error) {
	y.mu.Lock()
	defer y.mu.Unlock()
	y.asked++
	return true, nil
}

// TestStack_Agent keeps the destination's password with secret set, runs
// the agent with agent run and an approver written here, and moves rows
// through it.
func TestStack_Agent(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	name := stackDatabase(t, "vaulted")
	socket := filepath.Join(shortDir(t), "agent.sock")

	user := s.runtime()
	require.NoError(t, user.Set("SIPHON_AGENT_SOCK", socket))
	read, _ := reader("pass phrase", "pass phrase", stackPassword)
	out, _, err := s.run(user, []cli.Option{read}, "secret", "set", "stack", "--for", "vaulted")
	require.NoError(t, err)
	require.Contains(t, out, "Kept stack")

	runner := s.runtime()
	require.NoError(t, runner.Set("SIPHON_AGENT_SOCK", socket))
	approve := &sayYes{}
	done := make(chan error, 1)
	go func() {
		_, _, err := s.run(runner, []cli.Option{cli.WithApprover(approve), cli.WithHarden(func() error { return nil })}, "agent", "run")
		done <- err
	}()
	require.Eventually(t, func() bool {
		_, _, err := s.run(user, nil, "agent", "status")
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)

	read, _ = reader("pass phrase")
	_, _, err = s.run(user, []cli.Option{read}, "agent", "unlock")
	require.NoError(t, err)

	out, stderr, err := s.run(user, nil, "transfer", "--from", "src:shop", "--to", "vaulted:"+name, "--create-database", "-t", "customers")
	require.NoError(t, err, stderr)
	require.Contains(t, out, "Copied src into vaulted")
	require.Contains(t, stderr, "Got a session for stack.")
	require.NotContains(t, stderr+out, stackPassword)
	approve.mu.Lock()
	require.Positive(t, approve.asked)
	approve.mu.Unlock()

	_, _, err = s.run(user, nil, "agent", "stop")
	require.NoError(t, err)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the agent did not stop")
	}
}

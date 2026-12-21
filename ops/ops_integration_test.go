//go:build integration

package ops_test

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/jlrickert/siphon/ops"
	"github.com/stretchr/testify/require"
)

// These tests run ops with the real engines in the stack's tools
// container. They read the seeded shop on maria-src and pg-src through
// readonly connections, and write only into databases of their own on
// maria-dst and pg-dst, named after the test and dropped when it ends.
const (
	stackUser     = "siphon"
	stackPassword = "siphonpass"
	rootPassword  = "rootpass"
)

// stackDatabase grants the stack's user a database of t's own on
// maria-dst, named with suffix, that does not exist yet; it is dropped
// when t ends.
func stackDatabase(t *testing.T, suffix string) string {
	t.Helper()
	name := conformance.Name(t, suffix)
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = "root", rootPassword, "tcp", net.JoinHostPort("maria-dst", "3306")
	connector, err := mysql.NewConnector(cfg)
	require.NoError(t, err)
	root := sql.OpenDB(connector)
	ident := "`" + strings.ReplaceAll(name, "`", "``") + "`"
	drop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = root.ExecContext(ctx, "DROP DATABASE IF EXISTS "+ident)
	}
	drop()
	_, err = root.ExecContext(ctx(t), "GRANT ALL ON "+ident+".* TO 'siphon'@'%'")
	require.NoError(t, err)
	t.Cleanup(func() {
		drop()
		_, _ = root.ExecContext(context.Background(), "REVOKE ALL PRIVILEGES ON "+ident+".* FROM 'siphon'@'%'")
		_ = root.Close()
	})
	return name
}

// pgDatabase names a database of t's own on pg-dst, with suffix, that does
// not exist yet; it is dropped when t ends. The stack's user owns pg-dst,
// so the transfer itself creates it.
func pgDatabase(t *testing.T, suffix string) string {
	t.Helper()
	name := conformance.Name(t, suffix)
	drop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cfg, err := pgx.ParseConfig("host=pg-dst port=5432 user=" + stackUser + " password=" + stackPassword + " dbname=postgres sslmode=disable")
		require.NoError(t, err)
		conn, err := pgx.ConnectConfig(ctx, cfg)
		require.NoError(t, err)
		defer func() { _ = conn.Close(ctx) }()
		_, err = conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		require.NoError(t, err)
	}
	drop()
	t.Cleanup(drop)
	return name
}

// stackOps is ops with the real engines, on a runtime of the machine's
// files with a home of its own, reading only the configuration written
// here.
func stackOps(t *testing.T) (*ops.Ops, *toolkit.Runtime) {
	t.Helper()
	home := t.TempDir()
	rt, err := toolkit.NewTestRuntime("", home, "root")
	require.NoError(t, err)
	require.NoError(t, rt.Set("PATH", os.Getenv("PATH")))
	require.NoError(t, rt.Set("STACK_PASSWORD", stackPassword))
	cfg := `connections:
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
  pgsrc:
    engine: postgresql
    host: pg-src
    user: siphon
    password_env: STACK_PASSWORD
    readonly: true
  pgdst:
    engine: postgresql
    host: pg-dst
    user: siphon
    password_env: STACK_PASSWORD
  file:
    engine: sqlite
    path: ` + filepath.Join(home, "app.db") + `
`
	if state := os.Getenv("SIPHON_STACK_STATE"); state != "" {
		cfg += `  remote:
    engine: mariadb
    host: localhost
    user: siphon
    password_env: STACK_PASSWORD
    ssh:
      host: siphon-remote
      config_file: ` + filepath.Join(state, "ssh", "config") + `
`
	}
	path := filepath.Join(home, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(cfg), 0o600))
	o, err := ops.New(ops.Options{Runtime: rt, ConfigPath: path, VaultParams: cheap})
	require.NoError(t, err)
	return o, rt
}

func TestStack_PingInspectQuery(t *testing.T) {
	t.Parallel()
	o, _ := stackOps(t)
	targets := []string{"src:shop", "dst"}
	if os.Getenv("SIPHON_STACK_STATE") != "" {
		targets = append(targets, "remote")
	}
	r, err := o.Ping(ctx(t), reads, ops.PingRequest{Targets: targets})
	require.NoError(t, err)
	for _, c := range r.Connections {
		require.True(t, c.OK, "%s: %+v", c.Ref, c.Error)
		require.NotEmpty(t, c.Version)
	}

	in, err := o.Inspect(ctx(t), reads, ops.InspectRequest{Target: "src:shop"})
	require.NoError(t, err)
	require.NotEmpty(t, in.Inventory.Tables)

	q, err := o.Query(ctx(t), writes, ops.QueryRequest{Target: "src:shop", SQL: "SELECT COUNT(*) FROM customers"})
	require.NoError(t, err)
	require.True(t, q.ReadOnly, "src is readonly")
	_, err = o.Query(ctx(t), writes, ops.QueryRequest{Target: "src:shop", SQL: "DELETE FROM customers"})
	requireCode(t, err, ops.CodeReadOnly)
	_, err = o.Query(ctx(t), reads, ops.QueryRequest{Target: "dst", SQL: "CREATE DATABASE nope"})
	requireCode(t, err, ops.CodeReadOnly)
}

func TestStack_TransferBackupRestore(t *testing.T) {
	t.Parallel()
	o, rt := stackOps(t)
	copyDB := stackDatabase(t, "copy")
	restored := stackDatabase(t, "restored")

	_, err := o.Transfer(ctx(t), reads, ops.TransferRequest{From: "src:shop", To: "dst:" + copyDB, CreateDatabase: true})
	requireCode(t, err, ops.CodeWritesNotAllowed)

	plan, err := o.Transfer(ctx(t), reads, ops.TransferRequest{From: "src:shop", To: "dst:" + copyDB, CreateDatabase: true, DryRun: true})
	require.NoError(t, err)
	require.NotEmpty(t, plan.Plan)
	require.NotEmpty(t, plan.Pending)

	r, err := o.Transfer(ctx(t), writes, ops.TransferRequest{From: "src:shop", To: "dst:" + copyDB, CreateDatabase: true})
	require.NoError(t, err)
	require.Empty(t, r.Failed())
	require.Nil(t, r.Recovery)

	count := func(db, table string) string {
		q, err := o.Query(ctx(t), reads, ops.QueryRequest{Target: "dst:" + db, SQL: "SELECT COUNT(*) FROM " + table})
		require.NoError(t, err)
		return q.Rows[0][0]
	}
	src, err := o.Query(ctx(t), reads, ops.QueryRequest{Target: "src:shop", SQL: "SELECT COUNT(*) FROM orders"})
	require.NoError(t, err)
	require.Equal(t, src.Rows[0][0], count(copyDB, "orders"))

	// Again: what the destination would lose is backed up first.
	r, err = o.Transfer(ctx(t), writes, ops.TransferRequest{From: "src:shop", To: "dst:" + copyDB, Selection: ops.Selection{Tables: []string{"orders"}}})
	require.NoError(t, err)
	require.NotNil(t, r.Recovery)
	require.True(t, r.Recovery.Taken)
	require.True(t, strings.HasPrefix(filepath.Base(r.Recovery.Dir), "recovery-dst-"+copyDB+"-"))

	// A transfer into a file.
	out := filepath.Join(t.TempDir(), "shop.sql.zst")
	_, err = o.Transfer(ctx(t), writes, ops.TransferRequest{From: "src:shop", To: out, Selection: ops.Selection{Tables: []string{"customers"}}})
	require.NoError(t, err)
	_, err = rt.Stat(out, false)
	require.NoError(t, err)

	b, err := o.Backup(ctx(t), reads, ops.BackupRequest{From: "dst:" + copyDB, Name: "copy"})
	require.NoError(t, err)
	require.NotNil(t, b.Backup)
	_, err = o.BackupVerify(ctx(t), reads, ops.BackupVerifyRequest{Backup: "copy"})
	require.NoError(t, err)

	_, err = o.Restore(ctx(t), writes, ops.RestoreRequest{From: "copy", To: "dst:" + restored, CreateDatabase: true})
	require.NoError(t, err)
	require.Equal(t, count(copyDB, "orders"), count(restored, "orders"))

	_, err = o.Restore(ctx(t), writes, ops.RestoreRequest{From: "copy", To: "dst:" + restored})
	requireCode(t, err, ops.CodeNotEmpty)
}

// TestStack_Postgres pings, inspects and copies shop from pg-src into a
// database of the test's own on pg-dst, through the PostgreSQL engine
// ops.Engines() gives.
func TestStack_Postgres(t *testing.T) {
	t.Parallel()
	o, _ := stackOps(t)
	name := pgDatabase(t, "copy")

	r, err := o.Ping(ctx(t), reads, ops.PingRequest{Targets: []string{"pgsrc:shop", "pgdst"}})
	require.NoError(t, err)
	for _, c := range r.Connections {
		require.True(t, c.OK, "%s: %+v", c.Ref, c.Error)
		require.Equal(t, engine.PostgreSQL, c.Engine)
		require.NotEmpty(t, c.Version)
	}

	in, err := o.Inspect(ctx(t), reads, ops.InspectRequest{Target: "pgsrc:shop"})
	require.NoError(t, err)
	require.NotEmpty(t, in.Inventory.Tables)

	_, err = o.Query(ctx(t), writes, ops.QueryRequest{Target: "pgsrc:shop", SQL: "DELETE FROM customers"})
	requireCode(t, err, ops.CodeReadOnly)

	tr, err := o.Transfer(ctx(t), writes, ops.TransferRequest{From: "pgsrc:shop", To: "pgdst:" + name, CreateDatabase: true})
	require.NoError(t, err)
	require.Empty(t, tr.Failed())

	count := func(target string) string {
		q, err := o.Query(ctx(t), reads, ops.QueryRequest{Target: target, SQL: "SELECT COUNT(*) FROM orders"})
		require.NoError(t, err)
		return q.Rows[0][0]
	}
	require.Equal(t, count("pgsrc:shop"), count("pgdst:"+name))
}

// yes is the test's approver: it says yes, and keeps what it was shown.
type yes struct {
	mu      sync.Mutex
	prompts []broker.Prompt
}

func (y *yes) Approve(_ context.Context, p broker.Prompt) (bool, error) {
	y.mu.Lock()
	defer y.mu.Unlock()
	y.prompts = append(y.prompts, p)
	return true, nil
}

// TestStack_ThroughTheAgent keeps the destination's password in a vault of
// the test's own, runs an agent in the test with an approver written here,
// and moves rows through the agent's sessions: siphon never holds the
// password.
func TestStack_ThroughTheAgent(t *testing.T) {
	t.Parallel()
	o, rt := stackOps(t)
	name := stackDatabase(t, "vaulted")
	require.NoError(t, rt.Set(ops.EnvVault, filepath.Join(t.TempDir(), "vault")))
	require.NoError(t, rt.Set(ops.EnvAgentSocket, filepath.Join(shortDir(t), "agent.sock")))

	inv, _ := asking("pass phrase", "pass phrase", stackPassword)
	set, err := o.SecretSet(ctx(t), inv, ops.SecretSetRequest{Name: "stack", For: "vaulted"})
	require.NoError(t, err)
	require.True(t, set.Used)
	require.Equal(t, 3306, set.Bound.Port)

	approve := &yes{}
	run, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- o.AgentRun(run, reads, ops.AgentRunRequest{Wait: time.Minute}, ops.AgentRunOptions{Approver: approve})
	}()
	t.Cleanup(func() {
		stop()
		require.NoError(t, <-done)
	})
	require.Eventually(t, func() bool {
		_, err := o.AgentStatus(ctx(t), reads, ops.AgentRequest{})
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	inv, _ = asking("pass phrase")
	_, err = o.AgentUnlock(ctx(t), inv, ops.AgentRequest{})
	require.NoError(t, err)

	var waits []ops.Wait
	var mu sync.Mutex
	call := writes
	call.CommandLine = "siphon transfer (stack test)"
	call.OnWait = func(w ops.Wait) { mu.Lock(); waits = append(waits, w); mu.Unlock() }
	r, err := o.Transfer(ctx(t), call, ops.TransferRequest{
		From: "src:shop", To: "vaulted:" + name, CreateDatabase: true,
		Selection: ops.Selection{Tables: []string{"customers", "orders"}},
	})
	require.NoError(t, err)
	require.Empty(t, r.Failed())
	q, err := o.Query(ctx(t), reads, ops.QueryRequest{Target: "vaulted:" + name, SQL: "SELECT COUNT(*) FROM customers"})
	require.NoError(t, err)
	require.NotEqual(t, "0", q.Rows[0][0])

	approve.mu.Lock()
	defer approve.mu.Unlock()
	require.NotEmpty(t, approve.prompts, "the entry asks every time")
	require.Contains(t, approve.prompts[0].Text, "siphon transfer (stack test)")
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, waits)
	require.Equal(t, ops.WaitDone, waits[len(waits)-1].For)
	require.NotContains(t, fmt.Sprint(waits), stackPassword)
}

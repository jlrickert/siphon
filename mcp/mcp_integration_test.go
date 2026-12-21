//go:build integration

package mcp_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/jlrickert/siphon/mcp"
	"github.com/jlrickert/siphon/ops"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// These tests run the MCP server over ops with the real engines, in the
// stack's tools container. They read the seeded shop on maria-src and
// pg-src through readonly connections, and write only into databases of
// their own on maria-dst and pg-dst, named after the test and dropped when
// it ends.
const (
	stackPassword = "siphonpass"
	rootPassword  = "rootpass"
)

// mariaDatabase grants the stack's user a database of t's own on
// maria-dst, named with suffix, that does not exist yet; it is dropped
// when t ends.
func mariaDatabase(t *testing.T, suffix string) string {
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
// so a transfer creates it.
func pgDatabase(t *testing.T, suffix string) string {
	t.Helper()
	name := conformance.Name(t, suffix)
	drop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cfg, err := pgx.ParseConfig("host=pg-dst port=5432 user=siphon password=" + stackPassword + " dbname=postgres sslmode=disable")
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
func stackOps(t *testing.T) *ops.Ops {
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
`
	if state := os.Getenv("SIPHON_STACK_STATE"); state != "" {
		cfg += `  remote:
    engine: mariadb
    host: localhost
    user: siphon
    password_env: STACK_PASSWORD
    readonly: true
    ssh:
      host: siphon-remote
      config_file: ` + filepath.Join(state, "ssh", "config") + `
`
	}
	path := filepath.Join(home, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(cfg), 0o600))
	o, err := ops.New(ops.Options{Runtime: rt, ConfigPath: path})
	require.NoError(t, err)
	return o
}

// asJSON is v as JSON, without what differs from run to run.
func asJSON(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	delete(m, "elapsed")
	return m
}

// A tool gives what its operation gives, for every engine, and its
// connections are names only.
func TestStack_ToolsAreTheirOperations(t *testing.T) {
	t.Parallel()
	o := stackOps(t)
	session := connect(t, mcp.NewServer(o, reads), nil)
	inv := ops.Invocation{NamesOnly: true}

	list := ok[mcp.Connections](t, session, "connections", nil)
	require.NotEmpty(t, list.Connections)
	r := call(t, session, "connections", nil)
	for _, never := range []string{"maria-src", "pg-src", "siphon-remote", "siphon", stackPassword} {
		require.NotContains(t, r.Text, never)
	}

	pairs := [][2]string{{"src:shop", "dst"}, {"pgsrc:shop", "pgdst"}}
	if os.Getenv("SIPHON_STACK_STATE") != "" {
		pairs = append(pairs, [2]string{"remote:shop", "dst"})
	}
	for _, pair := range pairs {
		from, server := pair[0], pair[1]
		t.Run(strings.Split(from, ":")[0], func(t *testing.T) {
			to := server + ":" + conformance.Name(t, "never")

			ping := ok[ops.PingResult](t, session, "conn_test", map[string]any{"targets": []string{from, server}})
			for _, c := range ping.Connections {
				require.True(t, c.OK, "%+v", c.Error)
				require.NotEmpty(t, c.Version)
				require.Empty(t, c.Via)
			}

			args := map[string]any{
				"from": from, "to": to, "dry_run": true, "create_database": true,
				"tables": []string{"orders", "order_items"}, "limit": 10, "skip": []string{"triggers"},
			}
			got := ok[ops.TransferResult](t, session, "transfer", args)
			want, err := o.Transfer(ctx(t), inv, ops.TransferRequest{
				From: from, To: to, DryRun: true, CreateDatabase: true,
				Selection: ops.Selection{Tables: []string{"orders", "order_items"}, Limit: 10, Skip: []string{"triggers"}},
			})
			require.NoError(t, err)
			require.NotEmpty(t, got.Plan)
			require.Equal(t, asJSON(t, want), asJSON(t, got))

			b := ok[ops.BackupResult](t, session, "backup_create", map[string]any{"from": from, "dry_run": true, "exclude": []string{"customers"}})
			wantBackup, err := o.Backup(ctx(t), inv, ops.BackupRequest{From: from, DryRun: true, Selection: ops.Selection{Exclude: []string{"customers"}}})
			require.NoError(t, err)
			require.NotEmpty(t, b.Plan)
			require.Equal(t, wantBackup.Plan, b.Plan)

			in := ok[ops.InspectResult](t, session, "inspect", map[string]any{"target": from})
			wantInspect, err := o.Inspect(ctx(t), inv, ops.InspectRequest{Target: from})
			require.NoError(t, err)
			require.NotEmpty(t, in.Inventory.Tables)
			require.Equal(t, asJSON(t, wantInspect), asJSON(t, in))

			q := ok[ops.QueryResult](t, session, "query", map[string]any{"target": from, "sql": "SELECT id, email FROM customers ORDER BY id", "max_rows": 3})
			require.True(t, q.ReadOnly)
			require.Len(t, q.Rows, 3)
			require.True(t, q.Truncated)
			require.Equal(t, []string{"id", "email"}, q.Columns)
		})
	}

	// The server stops what the statement's wording does not give away.
	r = call(t, session, "query", map[string]any{"target": "pgsrc:shop", "sql": "SELECT nextval('orders_id_seq')"})
	require.True(t, r.Failed)
	require.Contains(t, r.Text, "read-only")
	fails(t, session, "query", map[string]any{"target": "dst", "sql": "CREATE DATABASE nope"}, ops.CodeReadOnly)
	fails(t, session, "transfer", map[string]any{"from": "src:shop", "to": "dst:x"}, ops.CodeWritesNotAllowed)
}

// With --allow-writes, a transfer, a backup and a restore run on MariaDB,
// with progress, into databases of the test's own.
func TestStack_TransferBackupRestore(t *testing.T) {
	t.Parallel()
	o := stackOps(t)
	copyDB := mariaDatabase(t, "copy")
	restored := mariaDatabase(t, "restored")
	var mu sync.Mutex
	var notes []*sdk.ProgressNotificationParams
	session := connect(t, mcp.NewServer(o, writes), func(p *sdk.ProgressNotificationParams) {
		mu.Lock()
		defer mu.Unlock()
		notes = append(notes, p)
	})

	tr := ok[ops.TransferResult](t, session, "transfer", map[string]any{"from": "src:shop", "to": "dst:" + copyDB, "create_database": true}, "copy")
	require.Empty(t, tr.Failed())
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(notes) > 0 && notes[len(notes)-1].Progress == float64(len(tr.Plan))
	}, 10*time.Second, 10*time.Millisecond)

	count := func(target, table string) string {
		q := ok[ops.QueryResult](t, session, "query", map[string]any{"target": target, "sql": "SELECT COUNT(*) FROM " + table})
		return q.Rows[0][0]
	}
	require.Equal(t, count("src:shop", "orders"), count("dst:"+copyDB, "orders"))

	// A query writes only when it asks.
	fails(t, session, "query", map[string]any{"target": "dst:" + copyDB, "sql": "DELETE FROM order_items"}, ops.CodeReadOnly)
	q := ok[ops.QueryResult](t, session, "query", map[string]any{"target": "dst:" + copyDB, "sql": "DELETE FROM order_items WHERE id < 0", "write": true})
	require.False(t, q.ReadOnly)
	fails(t, session, "query", map[string]any{"target": "src:shop", "sql": "DELETE FROM order_items", "write": true}, ops.CodeReadOnly)

	b := ok[ops.BackupResult](t, session, "backup_create", map[string]any{"from": "dst:" + copyDB, "name": "copy"})
	require.NotNil(t, b.Backup)
	ok[ops.BackupVerifyResult](t, session, "backup_verify", map[string]any{"backup": "copy"})
	list := ok[ops.BackupListResult](t, session, "backup_list", nil)
	require.Len(t, list.Backups, 1)

	rs := ok[ops.RestoreResult](t, session, "restore", map[string]any{"from": "copy", "to": "dst:" + restored, "create_database": true})
	require.Empty(t, rs.Failed())
	require.Equal(t, count("dst:"+copyDB, "orders"), count("dst:"+restored, "orders"))
	fails(t, session, "restore", map[string]any{"from": "copy", "to": "dst:" + restored}, ops.CodeNotEmpty)
}

// The same through PostgreSQL.
func TestStack_Postgres(t *testing.T) {
	t.Parallel()
	o := stackOps(t)
	name := pgDatabase(t, "copy")
	session := connect(t, mcp.NewServer(o, writes), nil)

	tr := ok[ops.TransferResult](t, session, "transfer", map[string]any{"from": "pgsrc:shop", "to": "pgdst:" + name, "create_database": true})
	require.Empty(t, tr.Failed())
	count := func(target string) string {
		q := ok[ops.QueryResult](t, session, "query", map[string]any{"target": target, "sql": "SELECT COUNT(*) FROM orders"})
		return q.Rows[0][0]
	}
	require.Equal(t, count("pgsrc:shop"), count("pgdst:"+name))
}

//go:build integration

package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/engine/postgres"
	"github.com/jlrickert/siphon/internal/cli"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// madeUpPassword is a password nothing else has, so wherever it turns up it was
// siphon that put it there.
func madeUpPassword(t *testing.T) string {
	t.Helper()
	return "e2e-" + rand.Text()
}

// mariaUser makes a user with a password on both MariaDB servers: it may read
// shop on the source, and has the databases given on the destination.
func mariaUser(t *testing.T, name, password string, databases ...string) {
	t.Helper()
	user := name + "@'%'"
	src, dst := stacktest.MariaSource.Root(t), stacktest.MariaDestination.Root(t)
	stacktest.Exec(t, src,
		"CREATE OR REPLACE USER "+user+" IDENTIFIED BY '"+password+"'",
		"GRANT SELECT, SHOW VIEW, TRIGGER, EVENT, LOCK TABLES ON shop.* TO "+user)
	t.Cleanup(func() { _, _ = src.ExecContext(context.Background(), "DROP USER IF EXISTS "+user) })
	stacktest.Exec(t, dst, "CREATE OR REPLACE USER "+user+" IDENTIFIED BY '"+password+"'")
	t.Cleanup(func() { _, _ = dst.ExecContext(context.Background(), "DROP USER IF EXISTS "+user) })
	for _, database := range databases {
		stacktest.Exec(t, dst, "GRANT ALL ON "+stacktest.MariaIdent(database)+".* TO "+user)
	}
}

// postgresUser makes a role with a password on both PostgreSQL servers: it may
// read everything on the source, so that nothing is granted in shop, whose
// dumps other tests compare, and make databases on the destination. What it
// owns goes with those, which must be reserved before.
func postgresUser(t *testing.T, name, password string) {
	t.Helper()
	for server, options := range map[stacktest.Postgres]string{
		stacktest.PostgresSource:      "IN ROLE pg_read_all_data",
		stacktest.PostgresDestination: "CREATEDB",
	} {
		conn := server.Conn(t, "postgres")
		drop := func() error {
			_, err := conn.Exec(context.Background(), "DROP ROLE IF EXISTS "+name)
			return err
		}
		require.NoError(t, drop())
		_, err := conn.Exec(stacktest.Context(t), "CREATE ROLE "+name+" LOGIN PASSWORD '"+password+"' "+options)
		require.NoError(t, err)
		t.Cleanup(func() { _ = drop() })
	}
}

// siphonOn runs siphon's command line with a configuration.
type siphonOn struct {
	rt     *toolkit.Runtime
	config string
	// secret is never printed.
	secret string
}

func (s siphonOn) run(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	rt := s.rt.Clone()
	require.NoError(t, rt.SetStream(&toolkit.Stream{In: &bytes.Buffer{}, Out: &out, Err: &errOut}))
	err := cli.Run(stacktest.Context(t), rt, cli.Build{}, append([]string{"--config", s.config}, args...))
	if s.secret != "" {
		require.NotContains(t, out.String()+errOut.String(), s.secret, "siphon %v printed the password", args)
	}
	return out.String(), errOut.String(), err
}

func (s siphonOn) ok(t *testing.T, args ...string) string {
	t.Helper()
	out, errOut, err := s.run(t, args...)
	require.NoError(t, err, "siphon %v\n%s", args, errOut)
	return out
}

// TestEndToEnd is siphon as a person uses it, for every engine: its commands,
// and a password that a program prints. While they run, the password is in no
// process's arguments or environment, and in no file but the private ones the
// client tools read, which are gone when they end.
func TestEndToEnd(t *testing.T) {
	password := madeUpPassword(t)
	const user = "t_e2e_cli"
	mariaCopy, mariaRestored := stacktest.MariaDestination.Reserve(t, "copy"), stacktest.MariaDestination.Reserve(t, "restored")
	mariaUser(t, user, password, mariaCopy, mariaRestored)
	postgresUser(t, user, password)
	pgCopy, pgRestored := stacktest.PostgresDestination.Reserve(t, "copy"), stacktest.PostgresDestination.Reserve(t, "restored")

	// The file the password command reads is the test's, and not under /tmp.
	keep, err := os.MkdirTemp("/var/tmp", "e2e-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(keep) })
	secret := filepath.Join(keep, "password")
	require.NoError(t, os.WriteFile(secret, []byte(password+"\n"), 0o600))
	id, err := age.GenerateHybridIdentity()
	require.NoError(t, err)
	identity := filepath.Join(keep, "identity")
	require.NoError(t, os.WriteFile(identity, []byte(id.String()+"\n"), 0o600))
	dir := t.TempDir()
	config := filepath.Join(dir, "config.yaml")
	server := fmt.Sprintf("user: %s, password_command: [cat, %s]", user, secret)
	require.NoError(t, os.WriteFile(config, fmt.Appendf(nil, `backup_dir: %[2]s/backups
encrypt_for: [%[4]s]
identity_command: [cat, %[5]s]
connections:
  maria-src: {engine: mariadb, host: maria-src, database: shop, readonly: true, %[1]s}
  maria-dst: {engine: mariadb, host: maria-dst, %[1]s}
  pg-src: {engine: postgresql, host: pg-src, database: shop, readonly: true, %[1]s}
  pg-dst: {engine: postgresql, host: pg-dst, %[1]s}
  lite-src: {engine: sqlite, path: %[3]s/sqlite/shop.db, readonly: true}
  lite-copy: {engine: sqlite, path: %[2]s/copy.db}
  lite-restored: {engine: sqlite, path: %[2]s/restored.db}
`, server, dir, stacktest.State(t), id.Recipient(), identity), 0o600))
	s := siphonOn{rt: stacktest.Runtime(t), config: config, secret: password}

	w := watch(password)
	t.Run("engines", func(t *testing.T) {
		for src, dst := range map[string][2]string{
			"maria-src": {"maria-dst:" + mariaCopy, "maria-dst:" + mariaRestored},
			"pg-src":    {"pg-dst:" + pgCopy, "pg-dst:" + pgRestored},
			"lite-src":  {"lite-copy", "lite-restored"},
		} {
			t.Run(src, func(t *testing.T) {
				t.Parallel()
				everyCommand(t, s, src, dst[0], dst[1])
			})
		}
	})
	require.NotEmpty(t, w.finish(t), "the tools' own files were not seen, so not checked")
}

// everyCommand takes shop from src into two databases that do not exist yet.
func everyCommand(t *testing.T, s siphonOn, src, copied, restored string) {
	count := func(target string) string {
		out := s.ok(t, "sql", target, "SELECT COUNT(*) AS n FROM order_items", "--format", "csv")
		require.Regexp(t, `^n\n[1-9]\d*\n$`, out)
		return out
	}
	require.Contains(t, s.ok(t, "conn", "test", src), " ok ")
	out := s.ok(t, "inspect", src)
	for _, table := range []string{"customers", "orders", "order_items", "products"} {
		require.Contains(t, out, table)
	}
	rows := count(src)
	_, _, err := s.run(t, "sql", src, "DELETE FROM order_items")
	require.Error(t, err, "%s is readonly", src)

	transfer := []string{"transfer", "--from", src, "--to", copied}
	require.Contains(t, s.ok(t, append(transfer, "--create-database", "-n")...), "Would copy")
	_, _, err = s.run(t, "inspect", copied)
	require.Error(t, err, "a dry run makes nothing")
	require.Contains(t, s.ok(t, append(transfer, "--create-database")...), "Copied")
	require.Equal(t, rows, count(copied))
	// Again: what the copy held is backed up first, but for a file's.
	_, errOut, err := s.run(t, append(transfer, "-t", "orders,order_items", "--backup-first")...)
	require.NoError(t, err, errOut)
	require.Equal(t, rows, count(copied))

	name := src + "-whole"
	s.ok(t, "backup", "create", "--from", copied, "--name", name)
	require.Regexp(t, name+".* encrypted\n", s.ok(t, "backup", "list"))
	s.ok(t, "backup", "verify", name)
	restore := []string{"restore", "--from", name, "--to", restored}
	s.ok(t, append(restore, "--create-database")...)
	require.Equal(t, rows, count(restored))
	out, _, err = s.run(t, append(restore, "--json")...)
	require.Error(t, err)
	require.Contains(t, out, `"code": "not-empty"`)
}

// Through sessions that are logged in already, neither siphon nor its tools
// hold the password: it is in no file at all.
func TestSessions_HoldNoPassword(t *testing.T) {
	password := madeUpPassword(t)
	const user = "t_e2e_session"
	copied := stacktest.MariaDestination.Reserve(t, "copy")
	mariaUser(t, user, password, copied)
	postgresUser(t, user, password)
	pgCopied := stacktest.PostgresDestination.Reserve(t, "copy")

	as := func(target engine.Target) engine.Target {
		target.User, target.Credential = user, engine.Password{Value: password}
		return target
	}
	w := watch(password)
	for _, move := range []struct {
		engine   engine.Engine
		from, to engine.Target
	}{
		{mariadb.New(), stacktest.MariaSource.Target("shop"), stacktest.MariaDestination.Target(copied)},
		{postgres.New(), stacktest.PostgresSource.Target("shop"), stacktest.PostgresDestination.Target(pgCopied)},
	} {
		client := stacktest.ClientOn(t, stacktest.Runtime(t), move.engine, &stacktest.Sessions{})
		result, err := stacktest.Transfer(t, client, siphon.TransferRequest{
			From: as(move.from), To: siphon.ToDatabase{Target: as(move.to), CreateDatabase: true},
		})
		stacktest.RequireDone(t, result, err)
	}
	require.Empty(t, w.finish(t), "a tool on a session needs no password file")
}

// The stack's own configuration reaches every server of it, those behind the
// SSH host too.
func TestStackConfiguration(t *testing.T) {
	stacktest.State(t)
	config, err := filepath.Abs("../../.siphon/config.yaml")
	require.NoError(t, err)
	s := siphonOn{rt: stacktest.Runtime(t), config: config}
	out := s.ok(t, "conn", "test", "--all")
	require.Equal(t, strings.Count(out, "\n")-1, strings.Count(out, " ok "), out)

	copied := stacktest.MariaDestination.Reserve(t, "copy")
	s.ok(t, "transfer", "--from", "remote", "--to", "dst-server:"+copied, "--create-database")
	count := "SELECT COUNT(*) FROM order_items"
	require.Equal(t, s.ok(t, "sql", "remote", count), s.ok(t, "sql", "dst-server:"+copied, count))
}

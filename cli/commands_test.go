package cli_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jlrickert/siphon/cli"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/stretchr/testify/require"
)

func TestConn_ListTestAddRemove(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())

	out, _, err := h.run("conn", "list")
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Equal(t, []string{"NAME", "ENGINE", "ADDRESS", "DATABASE", "SSH", "PASSWORD", "MODE"}, strings.Fields(lines[0]))
	require.Len(t, lines, 4)
	require.NotContains(t, out, password)

	out, _, err = h.run("conn", "list", "--json")
	require.NoError(t, err)
	env := readEnvelope(t, out)
	require.Equal(t, "conn-list", env.Op)
	require.True(t, env.OK)

	out, _, err = h.run("conn", "test", "dev:shop")
	require.NoError(t, err)
	require.Contains(t, out, "dev")
	require.Contains(t, out, "ok")
	require.Contains(t, out, "fake 9.9")

	out, stderr, err := h.run("conn", "test", "dev:shop", "nosuch")
	require.Error(t, err)
	require.Contains(t, out, "FAILED")
	require.Contains(t, stderr, "1 of 2")

	out, _, err = h.run("conn", "add", "prod", "mariadb://app@db.example:3306/shop", "--secret", "prod", "--project")
	require.NoError(t, err)
	require.Contains(t, out, "Added prod to ")
	require.Contains(t, out, ".siphon/config.yaml")

	_, stderr, err = h.run("conn", "add", "prod2", "mariadb://app@db.example/shop", "--host", "x")
	require.Error(t, err)
	require.Contains(t, stderr, "Error:")

	_, stderr, err = h.run("conn", "add", "x", "--engine", "sqlite", "--path", "a.db", "--project", "--local")
	require.Error(t, err)
	require.Contains(t, stderr, "none of the others")

	out, _, err = h.run("conn", "remove", "prod", "--project")
	require.NoError(t, err)
	require.Contains(t, out, "Removed prod from ")
}

func TestConfig_ShowAndEdit(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	out, _, err := h.run("config")
	require.NoError(t, err)
	require.Contains(t, out, "# from ")
	require.NotContains(t, out, password)
	require.Contains(t, out, "redacted")

	out, _, err = h.run("config", "--json")
	require.NoError(t, err)
	require.NotContains(t, out, password)
	require.Equal(t, "config-show", readEnvelope(t, out).Op)

	ed := &editor{edits: []string{"connections:\n  x:\n    engine: oracle\n"}}
	_, stderr, err := h.runWith("", []cli.Option{cli.WithEditor(ed)}, "config", "edit")
	require.Error(t, err)
	require.Contains(t, stderr, "kept in")

	data, err := h.rt.ReadFile(h.paths.UserConfig())
	require.NoError(t, err)
	ed = &editor{edits: []string{string(data) + "backup_dir: elsewhere\n"}}
	out, _, err = h.runWith("", []cli.Option{cli.WithEditor(ed)}, "config", "edit")
	require.NoError(t, err)
	require.Contains(t, out, "Wrote ")
}

// editor edits by writing what it is given.
type editor struct{ edits []string }

func (e *editor) Edit(_ context.Context, path string) error {
	edit := e.edits[0]
	e.edits = e.edits[1:]
	return os.WriteFile(path, []byte(edit), 0o600) //nolint:gosec // a host path, as an editor gets it
}

func (e *editor) Again(error) bool { return len(e.edits) > 0 }

func TestInspect(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())

	out, _, err := h.run("inspect", "dev:shop")
	require.NoError(t, err)
	require.Contains(t, out, "TYPE")
	require.Contains(t, out, "orders")
	require.Contains(t, out, "order_totals")

	out, _, err = h.run("inspect")
	require.NoError(t, err)
	require.Contains(t, out, "DATABASE")
	require.Contains(t, out, "shop")

	out, _, err = h.run("inspect", "nosuch", "--json")
	require.Error(t, err)
	env := readEnvelope(t, out)
	require.False(t, env.OK)
	require.Equal(t, "no-such-connection", env.Error.Code)
}

func TestSQL(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())

	out, _, err := h.run("sql", "dev:shop", "SELECT COUNT(*) FROM customers")
	require.NoError(t, err)
	require.Contains(t, out, "50")

	out, _, err = h.run("sql", "dev:shop", "SELECT id FROM customers WHERE id = 3", "--format", "csv")
	require.NoError(t, err)
	require.Equal(t, "id\n3\n", out)

	out, _, err = h.run("sql", "dev:shop", "SELECT id FROM customers WHERE id = 3", "--format", "json")
	require.NoError(t, err)
	require.JSONEq(t, `{"columns":["id"],"rows":[["3"]]}`, out)

	out, _, err = h.run("sql", "dev:shop", "SELECT id FROM customers WHERE id = 3", "--json")
	require.NoError(t, err)
	env := readEnvelope(t, out)
	require.Equal(t, "query", env.Op)

	out, _, err = h.runWith("SELECT COUNT(*) FROM orders", nil, "sql", "dev:shop", "-")
	require.NoError(t, err)
	require.Contains(t, out, "400")

	require.NoError(t, h.rt.WriteFile("q.sql", []byte("SELECT COUNT(*) FROM products"), 0o600))
	out, _, err = h.run("sql", "dev:shop", "--file", "q.sql")
	require.NoError(t, err)
	require.Contains(t, out, "30")

	_, stderr, err := h.run("sql", "dev:shop", "--read-only", "DELETE FROM customers")
	require.Error(t, err)
	require.Contains(t, stderr, "Error:")
	require.Equal(t, 50, rowsOf(t, h.server, "shop", "customers"))

	out, stderr, err = h.run("sql", "dev:shop", "DELETE FROM customers WHERE id > 40")
	require.NoError(t, err)
	require.Empty(t, out)
	require.Contains(t, stderr, "10 rows affected")

	_, _, err = h.run("sql", "dev:shop", "SELECT 1", "--format", "xml")
	require.Error(t, err)
	_, _, err = h.run("sql", "dev:shop")
	require.Error(t, err)
}

func TestTransfer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())

	out, _, err := h.run("transfer", "--from", "dev:shop", "--to", "dst:copy", "--create-database", "-n")
	require.NoError(t, err)
	require.Contains(t, out, "Would copy dev into dst.")
	require.Contains(t, out, "Before the steps:")
	require.Contains(t, out, "will be created")
	require.Contains(t, out, "STEP")
	_, ok := h.server.Get("copy")
	require.False(t, ok, "a dry run makes nothing")

	out, stderr, err := h.run("transfer", "--from", "dev:shop", "--to", "dst:copy", "--create-database", "-j", "2")
	require.NoError(t, err)
	require.Contains(t, out, "Copied dev into dst")
	require.Contains(t, stderr, "done")
	require.Contains(t, stderr, "orders")
	require.Equal(t, 400, rowsOf(t, h.server, "copy", "orders"))

	// Again, as JSON: what copy held is backed up first. The steps are
	// still shown as they finish, on standard error, apart from the
	// envelope.
	out, stderr, err = h.run("transfer", "--from", "dev:shop", "--to", "dst:copy", "-t", "orders", "--json")
	require.NoError(t, err)
	require.Contains(t, stderr, "done")
	require.Contains(t, stderr, "orders")
	env := readEnvelope(t, out)
	require.True(t, env.OK)
	var result struct {
		Recovery struct {
			Dir   string `json:"dir"`
			Taken bool   `json:"taken"`
		} `json:"recovery"`
		Steps []struct {
			Status string `json:"status"`
		} `json:"steps"`
	}
	require.NoError(t, json.Unmarshal(env.Result, &result))
	require.True(t, result.Recovery.Taken)
	require.Equal(t, "recovery-dst-copy-2026-12-21-10-30-15", filepath.Base(result.Recovery.Dir))
	require.NotEmpty(t, result.Steps)

	_, stderr, err = h.run("transfer", "--from", "dev:shop", "--to", "dst:copy", "--structure-only", "--data-only")
	require.Error(t, err)
	require.Contains(t, stderr, "Error:")

	_, _, err = h.run("transfer", "--from", "dev:shop", "--to", "out.sql.gz")
	require.NoError(t, err)
	_, err = h.rt.Stat("out.sql.gz", false)
	require.NoError(t, err)
}

func TestTransfer_ProfileAndFlags(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config(`transfers:
  nightly:
    from: dev:shop
    to: dst:copy
    tables: [orders]
    data_only: true
`)
	h.server.Put("shop", fakeengine.Shop())
	h.server.Put("copy", fakeengine.Shop())

	out, _, err := h.run("transfer", "--profile", "nightly", "-n")
	require.NoError(t, err)
	require.NotContains(t, out, "schema")

	// A flag given as false still wins over the profile.
	out, _, err = h.run("transfer", "--profile", "nightly", "--data-only=false", "-n")
	require.NoError(t, err)
	require.Contains(t, out, "schema")

	_, stderr, err := h.run("transfer", "--profile", "nope", "-n")
	require.Error(t, err)
	require.Contains(t, stderr, "nightly")

	// A where condition is TABLE=SQL.
	out, _, err = h.run("transfer", "--from", "dev:shop", "--to", "dst:copy", "-t", "orders",
		"--where", "orders=id <= 3", "--no-backup", "--json")
	require.NoError(t, err)
	require.True(t, readEnvelope(t, out).OK)
	require.Equal(t, 3, rowsOf(t, h.server, "copy", "orders"))
}

func TestBackupAndRestore(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())

	out, _, err := h.run("backup", "create", "--from", "dev:shop")
	require.NoError(t, err)
	require.Contains(t, out, "Backed up dev into ")
	require.Contains(t, out, "dev-shop-2026-12-21-10-30-15")

	_, _, err = h.run("backup", "create", "--from", "dev:shop", "--name", "few", "-t", "orders", "--compress", "gzip")
	require.NoError(t, err)

	out, _, err = h.run("backup", "list")
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 3)
	require.Contains(t, out, "partial")

	out, _, err = h.run("backup", "verify", "few")
	require.NoError(t, err)
	require.Contains(t, out, "is whole")

	out, _, err = h.run("backup", "extract", "few")
	require.NoError(t, err)
	require.Contains(t, out, "orders")
	_, _, err = h.run("backup", "extract", "few", "--json")
	require.Error(t, err)
	out, _, err = h.run("backup", "extract", "few", "-o", "few.sql")
	require.NoError(t, err)
	require.Contains(t, out, "few.sql")

	h.server.Put("restored", fakeengine.NewDB())
	out, _, err = h.run("restore", "--from", "few", "--to", "dst:restored", "-n")
	require.NoError(t, err)
	require.Contains(t, out, "Would restore few into dst")
	out, stderr, err := h.run("restore", "--from", "few", "--to", "dst:restored")
	require.NoError(t, err)
	require.Contains(t, out, "Restored few into dst")
	require.Contains(t, stderr, "notice:")
	require.Equal(t, 400, rowsOf(t, h.server, "restored", "orders"))

	out, stderr, err = h.run("restore", "--from", "few", "--to", "dst:restored", "--json")
	require.Error(t, err)
	require.Equal(t, "not-empty", readEnvelope(t, out).Error.Code)
	require.Contains(t, stderr, "force")
}

func TestSecret(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	require.NoError(t, h.rt.Set("SIPHON_VAULT", "vault"))

	// Nobody at a terminal: nothing is asked or made.
	_, stderr, err := h.run("secret", "set", "shop", "--for", "dev")
	require.Error(t, err)
	require.Contains(t, stderr, "terminal")

	_, _, err = h.run("secret", "set", "shop")
	require.Error(t, err, "--for is required")

	read, a := reader("pass phrase", "pass phrase", "s3cret")
	out, _, err := h.runWith("", []cli.Option{read}, "secret", "set", "shop", "--for", "dev", "--policy", "once")
	require.NoError(t, err)
	require.Contains(t, out, "Made the vault vault")
	require.Contains(t, out, "asks the first time after each unlock")
	require.Len(t, a.prompts, 3)

	read, _ = reader("pass phrase")
	out, _, err = h.runWith("", []cli.Option{read}, "secret", "list")
	require.NoError(t, err)
	require.Contains(t, out, "shop")
	require.Contains(t, out, "once")
	require.NotContains(t, out, "s3cret")

	read, _ = reader("wrong")
	out, _, err = h.runWith("", []cli.Option{read}, "secret", "list", "--json")
	require.Error(t, err)
	require.Equal(t, "wrong-passphrase", readEnvelope(t, out).Error.Code)

	read, _ = reader("pass phrase")
	out, _, err = h.runWith("", []cli.Option{read}, "secret", "remove", "shop")
	require.NoError(t, err)
	require.Contains(t, out, "Removed shop")
}

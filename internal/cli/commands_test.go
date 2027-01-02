package cli_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/jlrickert/siphon/internal/cli"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/internal/ops"
	"github.com/stretchr/testify/require"
)

func lines(s string) []string { return strings.Split(strings.TrimSpace(s), "\n") }

func TestConn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())

	out, _ := h.ok("conn", "list")
	require.Equal(t, []string{"NAME", "ENGINE", "ADDRESS", "DATABASE", "SSH", "PASSWORD", "MODE"}, strings.Fields(lines(out)[0]))
	require.Len(t, lines(out), 6)
	require.Equal(t, "conn-list", h.json("conn", "list").Op)

	out, _ = h.ok("conn", "test", "dev:shop")
	require.Contains(t, out, "ok")
	require.Contains(t, out, "fake 9.9")
	out, errOut, err := h.run("conn", "test", "dev:shop", "nosuch")
	require.Error(t, err)
	require.Contains(t, out, "FAILED")
	require.Contains(t, errOut, "1 of 2")

	out, _ = h.ok("conn", "add", "prod", "mariadb://app@db.example:3306/shop", "--password-env", "PROD", "--project")
	require.Contains(t, out, "Added prod to ")
	require.Contains(t, out, ".siphon/config.yaml")
	h.fails("conn", "add", "prod2", "mariadb://app@db.example/shop", "--host", "x")
	require.Contains(t, h.fails("conn", "add", "x", "--engine", "sqlite", "--path", "a.db", "--project", "--local"), "none of the others")
	out, _ = h.ok("conn", "remove", "prod", "--project")
	require.Contains(t, out, "Removed prod from ")
}

func TestConfig(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	out, _ := h.ok("config")
	require.Contains(t, out, "# from ")
	require.Contains(t, out, "redacted")
	require.Equal(t, "config-show", h.json("config").Op)

	before := h.Read(h.Paths.UserConfig())
	h.options = append(h.options, cli.WithEditor(&editor{edits: []string{"connections:\n  x:\n    engine: oracle\n", before + "backup_dir: elsewhere\n"}}))
	out, _ = h.ok("config", "edit")
	require.Contains(t, out, "Wrote ")
	require.Contains(t, h.Read(h.Paths.UserConfig()), "elsewhere")
}

// editor edits by writing what it is given.
type editor struct{ edits []string }

func (e *editor) Edit(_ context.Context, path string) error {
	edit := e.edits[0]
	e.edits = e.edits[1:]
	return os.WriteFile(path, []byte(edit), 0o600)
}

func (e *editor) Again(error) bool { return len(e.edits) > 0 }

func TestInspect(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	out, _ := h.ok("inspect", "dev:shop")
	require.Contains(t, out, "TYPE")
	require.Contains(t, out, "orders")
	require.Contains(t, out, "order_totals")
	out, _ = h.ok("inspect")
	require.Contains(t, out, "DATABASE")
	require.Contains(t, out, "shop")
}

func TestSQL(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	h.Write("q.sql", "SELECT COUNT(*) FROM products")
	h.in = "SELECT COUNT(*) FROM orders"
	three := "SELECT id FROM customers WHERE id = 3"
	for _, tc := range []struct {
		want string
		args []string
	}{
		{"50", []string{"SELECT COUNT(*) FROM customers"}},
		{"id\n3\n", []string{three, "--format", "csv"}},
		{"400", []string{"-"}},
		{"30", []string{"--file", "q.sql"}},
	} {
		out, _ := h.ok(append([]string{"sql", "dev:shop"}, tc.args...)...)
		require.Contains(t, out, tc.want)
	}
	out, _ := h.ok("sql", "dev:shop", three, "--format", "json")
	require.JSONEq(t, `{"columns":["id"],"rows":[["3"]]}`, out)
	require.Equal(t, "query", h.json("sql", "dev:shop", three).Op)

	h.fails("sql", "dev:shop", "--read-only", "DELETE FROM customers")
	require.Equal(t, 50, h.Rows("shop", "customers"))
	out, errOut := h.ok("sql", "dev:shop", "DELETE FROM customers WHERE id > 40")
	require.Empty(t, out)
	require.Contains(t, errOut, "10 rows affected")
	h.fails("sql", "dev:shop", "SELECT 1", "--format", "xml")
	h.fails("sql", "dev:shop")
}

func TestTransfer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	transfer := []string{"transfer", "--from", "dev:shop", "--to", "dst:copy"}

	out, _ := h.ok(append(transfer, "--create-database", "-n")...)
	require.Contains(t, out, "Would copy dev into dst.")
	require.Contains(t, out, "Before the steps:")
	require.Contains(t, out, "will be created")
	require.Contains(t, out, "STEP")
	_, ok := h.Server.Get("copy")
	require.False(t, ok, "a dry run makes nothing")

	out, errOut := h.ok(append(transfer, "--create-database", "-j", "2")...)
	require.Contains(t, out, "Copied dev into dst")
	require.Contains(t, errOut, "done")
	require.Contains(t, errOut, "orders")
	require.Equal(t, 400, h.Rows("copy", "orders"))

	// Again: what copy held is gone, or backed up first when asked for.
	_, errOut = h.ok(append(transfer, "-t", "orders")...)
	require.NotContains(t, errOut, "backup")
	_, errOut = h.ok(append(transfer, "-t", "orders", "--backup-first")...)
	require.Contains(t, errOut, "backup [1/")
	require.Contains(t, errOut, "What dst held is backed up in ")

	env := h.json(append(transfer, "-t", "orders", "--backup-first")...)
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
	require.Equal(t, "recovery-dst-copy-2026-12-21-10-30-15-2", filepath.Base(result.Recovery.Dir))
	require.NotEmpty(t, result.Steps)

	h.fails(append(transfer, "--structure-only", "--data-only")...)
	h.ok("transfer", "--from", "dev:shop", "--to", "out.sql.gz")
	_, err := h.Runtime.Stat("out.sql.gz", false)
	require.NoError(t, err)
}

func TestTransfer_ProfileAndFlags(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Configure(`transfers:
  nightly: {from: dev:shop, to: dst:copy, tables: [orders], data_only: true, limit: 5}
`)
	h.Server.Put("shop", fakeengine.Shop())
	h.Server.Put("copy", fakeengine.Shop())

	out, _ := h.ok("transfer", "--profile", "nightly", "-n")
	require.NotContains(t, out, "schema")
	// A flag given as false still wins over the profile, and so does one that
	// rules out what the profile has.
	for _, flag := range []string{"--data-only=false", "--structure-only"} {
		out, _ = h.ok("transfer", "--profile", "nightly", flag, "-n")
		require.Contains(t, out, "schema", flag)
	}
	require.Contains(t, h.fails("transfer", "--profile", "nope", "-n"), "nightly")

	// A condition is TABLE=SQL.
	h.ok("transfer", "--from", "dev:shop", "--to", "dst:copy", "-t", "orders", "--where", "orders=id <= 3")
	require.Equal(t, 3, h.Rows("copy", "orders"))
}

func TestBackupAndRestore(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())

	out, _ := h.ok("backup", "list")
	require.Contains(t, out, "No backups in ")
	out, _ = h.ok("backup", "create", "--from", "dev:shop")
	require.Contains(t, out, "Backed up dev into ")
	require.Contains(t, out, "dev-shop-2026-12-21-10-30-15")
	h.ok("backup", "create", "--from", "dev:shop", "--name", "few", "-t", "orders", "--compress", "gzip")
	out, _ = h.ok("backup", "list")
	require.Len(t, lines(out), 3)
	require.Contains(t, out, "partial")
	out, _ = h.ok("backup", "verify", "few")
	require.Contains(t, out, "is whole")
	out, _ = h.ok("backup", "extract", "few")
	require.Contains(t, out, "orders")
	out, _ = h.ok("backup", "extract", "few", "-o", "few.sql")
	require.Contains(t, out, "few.sql")

	h.Server.Put("restored", fakeengine.NewDB())
	restore := []string{"restore", "--from", "few", "--to", "dst:restored"}
	out, _ = h.ok(append(restore, "-n")...)
	require.Contains(t, out, "Would restore few into dst")
	out, errOut := h.ok(restore...)
	require.Contains(t, out, "Restored few into dst")
	require.Contains(t, errOut, "notice:")
	require.Equal(t, 400, h.Rows("restored", "orders"))
	require.Equal(t, "not-empty", h.json(restore...).Error.Code)
	require.Contains(t, h.fails(restore...), "--force")
}

// loadsFail is a machine whose tool that loads always fails.
func loadsFail(o *ops.Options) {
	find := o.LookPath
	o.LookPath = func(name string) (string, error) {
		if strings.Contains(name, "load") {
			return exec.LookPath("false")
		}
		return find(name)
	}
}

// A run that fails never says on standard output that it was done, whether a
// step failed or not.
func TestFailedRun(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	h.ok("backup", "create", "--from", "dev:shop", "--name", "kept")
	h.Server.Put("restored", fakeengine.NewDB())
	fakes := h.options
	noTools := append(fakes[:1:1], cli.WithOps(func(o *ops.Options) {
		o.LookPath = func(name string) (string, error) { return "", errors.New(name + ": not found") }
	}))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, args := range [][]string{
		{"backup", "create", "--from", "dev:shop", "--name", "failed"},
		{"transfer", "--from", "dev:shop", "--to", "dst:copy", "--create-database"},
		{"restore", "--from", "kept", "--to", "dst:restored"},
	} {
		h.ctx, h.options = context.Background(), noTools
		out, errOut, err := h.run(args...)
		require.Error(t, err)
		require.Empty(t, out)
		require.Contains(t, errOut, "Error:")
		require.False(t, h.json(args...).OK)

		h.ctx, h.options = cancelled, fakes
		out, _, err = h.run(args...)
		require.Error(t, err)
		require.Empty(t, out)
	}
	_, ok := h.Server.Get("copy")
	require.False(t, ok, "no transfer ran")
	db, _ := h.Server.Get("restored")
	require.True(t, db.IsEmpty(), "no restore ran")
}

// What a transfer replaced is wanted most when it failed: it says where the
// backup is.
func TestFailedTransfer_NamesItsRecoveryBackup(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	h.Server.Put("copy", fakeengine.Shop())
	h.options = append(h.options, cli.WithOps(loadsFail))
	args := []string{"transfer", "--from", "dev:shop", "--to", "dst:copy", "--backup-first"}
	out, errOut, err := h.run(args...)
	require.Error(t, err)
	require.Empty(t, out)
	require.Contains(t, errOut, "What dst held is backed up in ")
	require.Contains(t, string(h.json(args...).Result), `"taken": true`)
}

func TestCompletion(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Configure("table_groups:\n  sales: {tables: [orders]}\n")
	h.Server.Put("shop", fakeengine.Shop())
	h.ok("backup", "create", "--from", "dev:shop", "--name", "kept")
	for want, args := range map[string][]string{
		"noport":   {"inspect", ""},
		"dst":      {"transfer", "--to", ""},
		"sales":    {"transfer", "--group", ""},
		"kept":     {"restore", "--from", ""},
		"routines": {"transfer", "--skip", ""},
		"gzip":     {"backup", "create", "--compress", ""},
	} {
		out, _ := h.ok(append([]string{"__complete"}, args...)...)
		require.Contains(t, lines(out), want, args)
	}
}

func TestBackup_EncryptedOnTheCommandLine(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	id, err := age.GenerateHybridIdentity()
	require.NoError(t, err)
	h.Write("mine.txt", id.String())
	h.Write("mine.pub", id.Recipient().String())

	out, _ := h.ok("backup", "create", "--from", "dev:shop", "--name", "one", "--encrypt-for", "mine.pub", "-n")
	require.Contains(t, out, ", encrypted.")
	out, _ = h.ok("backup", "create", "--from", "dev:shop", "--name", "one", "--encrypt-for", "mine.pub")
	require.Contains(t, out, ", encrypted: ")
	out, errOut := h.ok("backup", "list")
	require.Regexp(t, `(?m)^one +locked$`, out)
	require.Contains(t, errOut, "needs a private key")
	out, errOut = h.ok("backup", "list", "--identity", "mine.txt")
	require.Regexp(t, `(?m)^one .* encrypted$`, out)
	require.Empty(t, errOut)
	h.ok("backup", "verify", "one", "--identity", "mine.txt")
	out, _ = h.ok("backup", "extract", "one", "--identity", "mine.txt")
	require.Contains(t, out, "orders")
	h.Server.Put("restored", fakeengine.NewDB())
	h.ok("restore", "--from", "one", "--to", "dst:restored", "--identity", "mine.txt")
	require.Equal(t, 400, h.Rows("restored", "orders"))
}

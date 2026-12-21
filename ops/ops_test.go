package ops_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/ops"
	"github.com/stretchr/testify/require"
)

func TestPing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	h.server.Put("shop", fakeengine.Shop())

	r, err := h.ops.Ping(ctx(t), reads, ops.PingRequest{Targets: []string{"dev:shop", "dst"}})
	require.NoError(t, err)
	require.Len(t, r.Connections, 2)
	require.True(t, r.Connections[0].OK)
	require.Equal(t, "dev", r.Connections[0].Target)
	require.Equal(t, "fake 9.9", r.Connections[0].Version)
	require.Equal(t, engine.MariaDB, r.Connections[0].Engine)

	// None is the default connection.
	r, err = h.ops.Ping(ctx(t), reads, ops.PingRequest{})
	require.NoError(t, err)
	require.Equal(t, "", r.Connections[0].Ref)
	require.Equal(t, "dev", r.Connections[0].Target)
}

func TestPing_SaysWhichFailed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")

	r, err := h.ops.Ping(ctx(t), reads, ops.PingRequest{Targets: []string{"dev", "nosuch", "dev:missing"}})
	requireCode(t, err, ops.CodeSomeFailed)
	require.ErrorContains(t, err, "2 of 3")
	require.True(t, r.Connections[0].OK)
	require.False(t, r.Connections[1].OK)
	require.Equal(t, ops.CodeNoConnection, r.Connections[1].Error.Code)
	require.Equal(t, ops.CodeInternal, r.Connections[2].Error.Code)
	require.Contains(t, r.Connections[2].Error.Message, "unknown database missing")

	_, err = h.ops.Ping(ctx(t), reads, ops.PingRequest{All: true, Targets: []string{"dev"}})
	requireCode(t, err, ops.CodeInvalid)
}

func TestPing_All(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	r, err := h.ops.Ping(ctx(t), reads, ops.PingRequest{All: true})
	requireCode(t, err, ops.CodeSomeFailed)
	var names []string
	for _, c := range r.Connections {
		names = append(names, c.Ref)
	}
	require.Equal(t, []string{"dev", "dst", "file", "noport", "ro"}, names)
}

func TestResolve_FillsTheEnginesPort(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	list, err := h.ops.ConnList(ctx(t), reads, ops.ConnListRequest{})
	require.NoError(t, err)
	var noport ops.ConnInfo
	for _, c := range list.Connections {
		if c.Name == "noport" {
			noport = c
		}
	}
	require.Equal(t, "db.example:7", noport.Address)
}

func TestNamesOnly(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	inv := reads
	inv.NamesOnly = true
	_, err := h.ops.Inspect(ctx(t), inv, ops.InspectRequest{Target: "mariadb://app@db.example/shop"})
	requireCode(t, err, ops.CodeNotAConnection)
	_, err = h.ops.Inspect(ctx(t), inv, ops.InspectRequest{Target: "dev", Reach: ops.Reach{SSH: "bastion"}})
	requireCode(t, err, ops.CodeNotAConnection)
}

func TestInspect(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	h.server.Put("shop", fakeengine.Shop())

	r, err := h.ops.Inspect(ctx(t), reads, ops.InspectRequest{Target: "dev:shop"})
	require.NoError(t, err)
	require.Equal(t, "shop", r.Database)
	require.Len(t, r.Inventory.Tables, 4)

	r, err = h.ops.Inspect(ctx(t), reads, ops.InspectRequest{Target: "dev"})
	require.NoError(t, err)
	require.Len(t, r.Databases, 1)
}

func TestQuery_WritePolicy(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	h.server.Put("shop", fakeengine.Shop())

	r, err := h.ops.Query(ctx(t), reads, ops.QueryRequest{Target: "dev:shop", SQL: "SELECT COUNT(*) FROM customers"})
	require.NoError(t, err)
	require.True(t, r.ReadOnly, "a call that may not write queries read-only")
	require.Equal(t, [][]string{{"50"}}, r.Rows)

	_, err = h.ops.Query(ctx(t), reads, ops.QueryRequest{Target: "dev:shop", SQL: "DELETE FROM customers"})
	requireCode(t, err, ops.CodeReadOnly)
	require.Equal(t, 50, rowsOf(t, h.server, "shop", "customers"))

	_, err = h.ops.Query(ctx(t), writes, ops.QueryRequest{Target: "dev:shop", SQL: "DELETE FROM customers", ReadOnly: true})
	requireCode(t, err, ops.CodeReadOnly)
	_, err = h.ops.Query(ctx(t), writes, ops.QueryRequest{Target: "ro:shop", SQL: "DELETE FROM customers"})
	requireCode(t, err, ops.CodeReadOnly)

	r, err = h.ops.Query(ctx(t), writes, ops.QueryRequest{Target: "dev:shop", SQL: "DELETE FROM customers WHERE id > 10"})
	require.NoError(t, err)
	require.False(t, r.ReadOnly)
	require.Equal(t, int64(40), r.Affected)
	require.Equal(t, 10, rowsOf(t, h.server, "shop", "customers"))

	_, err = h.ops.Query(ctx(t), writes, ops.QueryRequest{Target: "dev:shop", SQL: "SELECT 1", MaxRows: -1})
	requireCode(t, err, ops.CodeInvalid)
}

func TestTransfer_WritePolicy(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	h.server.Put("shop", fakeengine.Shop())
	h.server.Put("copy", fakeengine.NewDB())

	_, err := h.ops.Transfer(ctx(t), reads, ops.TransferRequest{From: "dev:shop", To: "dst:copy"})
	requireCode(t, err, ops.CodeWritesNotAllowed)
	require.ErrorContains(t, err, "dry_run")

	r, err := h.ops.Transfer(ctx(t), reads, ops.TransferRequest{From: "dev:shop", To: "dst:copy", DryRun: true})
	require.NoError(t, err)
	require.True(t, r.DryRun)
	require.NotEmpty(t, r.Plan)
	require.Empty(t, r.Steps)
	db, _ := h.server.Get("copy")
	require.True(t, db.IsEmpty(), "a dry run writes nothing")
}

func TestTransfer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	h.server.Put("shop", fakeengine.Shop())

	var events []engine.Event
	inv := writes
	inv.OnEvent = func(e engine.Event) { events = append(events, e) }
	// A server named without a database takes the source's name; it is
	// made when asked.
	r, err := h.ops.Transfer(ctx(t), inv, ops.TransferRequest{From: "dev:shop", To: "dst", CreateDatabase: true, Selection: ops.Selection{Tables: []string{"customers"}}})
	_ = r
	requireCode(t, err, ops.CodeSameDatabase)

	r, err = h.ops.Transfer(ctx(t), inv, ops.TransferRequest{From: "dev:shop", To: "dst:copy", CreateDatabase: true})
	require.NoError(t, err)
	require.False(t, r.DryRun)
	require.Equal(t, "dev", r.From)
	require.Equal(t, "dst", r.To)
	require.NotEmpty(t, r.Steps)
	require.Empty(t, r.Failed())
	require.Positive(t, r.Bytes)
	require.Nil(t, r.Recovery, "nothing to lose in a new database")
	require.NotEmpty(t, events)
	require.Equal(t, 400, rowsOf(t, h.server, "copy", "orders"))

	// Again: what copy holds is backed up first, into the backup directory.
	r, err = h.ops.Transfer(ctx(t), inv, ops.TransferRequest{From: "dev:shop", To: "dst:copy", Selection: ops.Selection{Tables: []string{"orders"}}})
	require.NoError(t, err)
	require.NotNil(t, r.Recovery)
	require.True(t, r.Recovery.Taken)
	root := h.ops.Config().BackupRoot(nil)
	require.Equal(t, filepath.Join(root, "recovery-dst-copy-2026-12-21-10-30-15"), r.Recovery.Dir)
	list, err := h.ops.BackupList(ctx(t), reads, ops.BackupListRequest{})
	require.NoError(t, err)
	require.Len(t, list.Backups, 1)
	require.Equal(t, []string{"orders"}, tablesOf(t, h, list.Backups[0].Dir))

	// A second one, at the same time, takes a name of its own.
	r, err = h.ops.Transfer(ctx(t), inv, ops.TransferRequest{From: "dev:shop", To: "dst:copy", Selection: ops.Selection{Tables: []string{"orders"}}})
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "recovery-dst-copy-2026-12-21-10-30-15-2"), r.Recovery.Dir)

	// No backup when asked for none.
	r, err = h.ops.Transfer(ctx(t), inv, ops.TransferRequest{From: "dev:shop", To: "dst:copy", NoBackup: true})
	require.NoError(t, err)
	require.Nil(t, r.Recovery)
}

func tablesOf(t *testing.T, h *harness, dir string) []string {
	t.Helper()
	v, err := h.ops.BackupVerify(ctx(t), reads, ops.BackupVerifyRequest{Backup: dir})
	require.NoError(t, err)
	var data struct {
		Tables []struct{ Name string } `json:"tables"`
	}
	raw, err := h.rt.ReadFile(filepath.Join(dir, "manifest.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &data))
	require.Equal(t, len(data.Tables), v.Tables)
	var names []string
	for _, table := range data.Tables {
		names = append(names, table.Name)
	}
	return names
}

func TestTransfer_ServerTakesTheSourcesName(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config(`  other:
    engine: mariadb
    host: 127.0.0.1
    port: 1
    user: app
    databases: [app_*]
`)
	h.server.Put("shop", fakeengine.Shop())
	_, err := h.ops.Transfer(ctx(t), reads, ops.TransferRequest{From: "dev:shop", To: "other", DryRun: true})
	requireCode(t, err, ops.CodeDatabaseNotAllow)
	require.ErrorContains(t, err, "would take the source's database, shop")
}

func TestTransfer_IntoAFile(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	h.server.Put("shop", fakeengine.Shop())

	r, err := h.ops.Transfer(ctx(t), writes, ops.TransferRequest{From: "dev:shop", To: "out/shop.sql.gz"})
	require.NoError(t, err)
	require.Equal(t, "out/shop.sql.gz", r.To)
	require.Nil(t, r.Recovery)
	_, err = h.rt.Stat("out/shop.sql.gz", false)
	require.NoError(t, err)

	_, err = h.ops.Transfer(ctx(t), writes, ops.TransferRequest{From: "dev:shop", To: "out/x.sql", ToSSH: "bastion"})
	requireCode(t, err, ops.CodeInvalid)
}

func TestTransfer_Options(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	h.server.Put("shop", fakeengine.Shop())
	h.server.Put("copy", fakeengine.NewDB())
	dry := func(req ops.TransferRequest) error {
		req.From, req.To, req.DryRun = "dev:shop", "dst:copy", true
		_, err := h.ops.Transfer(ctx(t), reads, req)
		return err
	}
	requireCode(t, dry(ops.TransferRequest{StructureOnly: true, DataOnly: true}), ops.CodeInvalid)
	requireCode(t, dry(ops.TransferRequest{Snapshot: true, Lock: true}), ops.CodeInvalid)
	requireCode(t, dry(ops.TransferRequest{Snapshot: true, ChunkRows: 10}), ops.CodeInvalid)
	requireCode(t, dry(ops.TransferRequest{ChunkRows: -2}), ops.CodeInvalid)
	requireCode(t, dry(ops.TransferRequest{OnError: "maybe"}), ops.CodeInvalid)
	requireCode(t, dry(ops.TransferRequest{Selection: ops.Selection{Only: []string{"views"}, Tables: []string{"orders"}}}), ops.CodeInvalid)
	requireCode(t, dry(ops.TransferRequest{Selection: ops.Selection{Include: []string{"views"}, Skip: []string{"views"}}}), ops.CodeInvalid)
	requireCode(t, dry(ops.TransferRequest{Selection: ops.Selection{Include: []string{"tables"}}}), ops.CodeInvalid)
	requireCode(t, dry(ops.TransferRequest{Selection: ops.Selection{Groups: []string{"nosuch"}}}), ops.CodeNoGroup)
	requireCode(t, dry(ops.TransferRequest{Selection: ops.Selection{Since: "yesterday", TimeColumn: []string{"created_at"}}}), ops.CodeInvalid)
	requireCode(t, dry(ops.TransferRequest{Selection: ops.Selection{TimeColumn: []string{"=x"}}}), ops.CodeInvalid)
	require.NoError(t, dry(ops.TransferRequest{Snapshot: true}))
	require.NoError(t, dry(ops.TransferRequest{ChunkRows: -1, OnError: "continue", Jobs: 2}))
	require.NoError(t, dry(ops.TransferRequest{Selection: ops.Selection{Only: []string{"views", "routines"}}}))

	// Rows since a date, by a time column.
	r, err := h.ops.Transfer(ctx(t), writes, ops.TransferRequest{
		From: "dev:shop", To: "dst:copy", NoBackup: true,
		Selection: ops.Selection{Tables: []string{"orders"}, Since: "2025-12-01", TimeColumn: []string{"orders=created_at"}},
	})
	require.NoError(t, err)
	require.Less(t, rowsOf(t, h.server, "copy", "orders"), 400)
	require.Positive(t, rowsOf(t, h.server, "copy", "orders"))
	require.NotEmpty(t, r.Notices)
}

func TestTransfer_Profile(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config(`table_groups:
  sales:
    tables: [orders, order_items]
transfers:
  nightly:
    from: dev:shop
    to: dst:copy
    groups: [sales]
    data_only: true
    on_error: continue
  broken:
    from: dev:shop
    tables: [orders]
    form: oops
`)
	h.server.Put("shop", fakeengine.Shop())
	h.server.Put("copy", fakeengine.Shop())

	r, err := h.ops.Transfer(ctx(t), reads, ops.TransferRequest{Profile: "nightly", DryRun: true})
	require.NoError(t, err)
	require.Equal(t, "dev", r.From)
	require.Equal(t, "dst", r.To)
	for _, s := range r.Plan {
		require.Contains(t, []string{"orders", "order_items"}, s.Covers.Table, "the group's tables only")
	}

	// What the request gives wins over the profile.
	h.server.Put("other", fakeengine.Shop())
	r, err = h.ops.Transfer(ctx(t), reads, ops.TransferRequest{Profile: "nightly", To: "dst:other", DryRun: true, Selection: ops.Selection{Tables: []string{"customers"}}})
	require.NoError(t, err)
	require.Equal(t, "dst", r.To)
	tables := map[string]bool{}
	for _, s := range r.Plan {
		tables[s.Covers.Table] = true
	}
	require.True(t, tables["customers"])
	require.True(t, tables["orders"], "the group still adds its tables: groups and tables are two keys")

	// A key given as its zero value still wins, when Given says so.
	r, err = h.ops.Transfer(ctx(t), reads, ops.TransferRequest{Profile: "nightly", DryRun: true, Given: []string{"data_only"}})
	require.NoError(t, err)
	hasSchema := false
	for _, s := range r.Plan {
		hasSchema = hasSchema || s.Phase == "schema"
	}
	require.True(t, hasSchema, "data_only given as false overrides the profile")

	_, err = h.ops.Transfer(ctx(t), reads, ops.TransferRequest{Profile: "broken", DryRun: true})
	requireCode(t, err, ops.CodeConfig)
	require.ErrorContains(t, err, "form")

	_, err = h.ops.Transfer(ctx(t), reads, ops.TransferRequest{Profile: "nosuch", DryRun: true})
	requireCode(t, err, ops.CodeNoProfile)
	require.ErrorContains(t, err, "broken, nightly")
}

func TestBackup_ListVerifyExtractRestore(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	h.server.Put("shop", fakeengine.Shop())

	dry, err := h.ops.Backup(ctx(t), reads, ops.BackupRequest{From: "dev:shop", DryRun: true})
	require.NoError(t, err)
	require.True(t, dry.DryRun)
	root := h.ops.Config().BackupRoot(nil)
	require.Equal(t, filepath.Join(root, "dev-shop-2026-12-21-10-30-15"), dry.Dir)
	_, err = h.rt.Stat(dry.Dir, false)
	require.Error(t, err, "a dry run makes nothing")

	// A backup writes only a new directory: a call that may not write may
	// take one.
	b, err := h.ops.Backup(ctx(t), reads, ops.BackupRequest{From: "dev:shop"})
	require.NoError(t, err)
	require.NotNil(t, b.Backup)
	require.Equal(t, 4, b.Backup.Tables)
	require.False(t, b.Backup.Partial)

	named, err := h.ops.Backup(ctx(t), reads, ops.BackupRequest{From: "dev:shop", Name: "before", Compress: "gzip", Selection: ops.Selection{Tables: []string{"orders"}}})
	require.NoError(t, err)
	require.True(t, named.Backup.Partial)
	_, err = h.ops.Backup(ctx(t), reads, ops.BackupRequest{From: "dev:shop", Name: "a/b"})
	requireCode(t, err, ops.CodeInvalid)
	_, err = h.ops.Backup(ctx(t), reads, ops.BackupRequest{From: "dev:shop", Name: "before"})
	requireCode(t, err, ops.CodeBackupExists)
	_, err = h.ops.Backup(ctx(t), reads, ops.BackupRequest{From: "dev:shop", Compress: "lz4"})
	requireCode(t, err, ops.CodeInvalid)

	list, err := h.ops.BackupList(ctx(t), reads, ops.BackupListRequest{})
	require.NoError(t, err)
	require.Len(t, list.Backups, 2)
	require.ElementsMatch(t, []string{"before", "dev-shop-2026-12-21-10-30-15"}, h.ops.BackupNames(ctx(t)))

	v, err := h.ops.BackupVerify(ctx(t), reads, ops.BackupVerifyRequest{Backup: "before"})
	require.NoError(t, err)
	require.Equal(t, 1, v.Tables)
	_, err = h.ops.BackupVerify(ctx(t), reads, ops.BackupVerifyRequest{Backup: "nosuch"})
	requireCode(t, err, ops.CodeNoSuchBackup)

	var out bytes.Buffer
	x, err := h.ops.BackupExtract(ctx(t), reads, ops.BackupExtractRequest{Backup: "before"}, &out)
	require.NoError(t, err)
	require.Equal(t, int64(out.Len()), x.Bytes)
	require.Contains(t, out.String(), "orders")
	x, err = h.ops.BackupExtract(ctx(t), reads, ops.BackupExtractRequest{Backup: "before", Output: "before.sql"}, nil)
	require.NoError(t, err)
	require.Equal(t, "before.sql", x.Output)
	data, err := h.rt.ReadFile("before.sql")
	require.NoError(t, err)
	require.Equal(t, out.String(), string(data))

	// Restore: a dry run may be planned by a call that may not write.
	h.server.Put("restored", fakeengine.NewDB())
	_, err = h.ops.Restore(ctx(t), reads, ops.RestoreRequest{From: "before", To: "dst:restored"})
	requireCode(t, err, ops.CodeWritesNotAllowed)
	plan, err := h.ops.Restore(ctx(t), reads, ops.RestoreRequest{From: "before", To: "dst:restored", DryRun: true})
	require.NoError(t, err)
	require.True(t, plan.DryRun)
	require.True(t, contains(noticeCodes(plan.Notices), "backup-partial"))

	r, err := h.ops.Restore(ctx(t), writes, ops.RestoreRequest{From: "before", To: "dst:restored"})
	require.NoError(t, err)
	require.Empty(t, r.Failed())
	require.Equal(t, 400, rowsOf(t, h.server, "restored", "orders"))

	_, err = h.ops.Restore(ctx(t), writes, ops.RestoreRequest{From: "before", To: "dst:restored"})
	requireCode(t, err, ops.CodeNotEmpty)
	require.ErrorContains(t, err, "force")
	_, err = h.ops.Restore(ctx(t), writes, ops.RestoreRequest{From: "before", To: "dst:restored", Force: true})
	require.NoError(t, err)

	// A path is a backup's directory, wherever it is.
	_, err = h.ops.Restore(ctx(t), writes, ops.RestoreRequest{From: b.Dir, To: "dst:whole", CreateDatabase: true})
	require.NoError(t, err)
	require.Equal(t, 50, rowsOf(t, h.server, "whole", "customers"))
}

func noticeCodes(ns []ops.Notice) []string {
	var codes []string
	for _, n := range ns {
		codes = append(codes, n.Code)
	}
	return codes
}

func TestBackup_NameFormat(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("backup_dir: saved\nbackup_name_format: \"{{.Engine}}/{{.Database}} at {{.Date}}\"\n")
	h.server.Put("shop", fakeengine.Shop())
	r, err := h.ops.Backup(ctx(t), reads, ops.BackupRequest{From: "dev:shop", DryRun: true})
	require.NoError(t, err)
	require.Equal(t, "mariadb_shop_at_2026-12-21", filepath.Base(r.Dir))
	require.Equal(t, "saved", filepath.Base(filepath.Dir(r.Dir)))

	name, err := ops.BackupName("", engine.Target{Kind: engine.SQLite, Address: engine.Address{Path: "/data/app.db"}}, testNow)
	require.NoError(t, err)
	require.Equal(t, "sqlite-app.db-2026-12-21-10-30-15", name)
	_, err = ops.BackupName("{{.Nope}}", engine.Target{Name: "x"}, testNow)
	require.Error(t, err)
}

func TestParseTime(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Time{
		"":                    {},
		"7d":                  now.AddDate(0, 0, -7),
		"36h":                 now.Add(-36 * time.Hour),
		"90m":                 now.Add(-90 * time.Minute),
		"2w":                  now.AddDate(0, 0, -14),
		"2026-12-01":          time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		"2026-12-01 08:30":    time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC),
		"2026-12-01T08:30:05": time.Date(2026, 12, 1, 8, 30, 5, 0, time.UTC),
	} {
		got, err := ops.ParseTime(value, now)
		require.NoError(t, err, value)
		require.True(t, want.Equal(got), "%s: %s, want %s", value, got, want)
	}
	for _, bad := range []string{"7x", "-3d", "soon", "d"} {
		_, err := ops.ParseTime(bad, now)
		require.Error(t, err, bad)
	}
}

func TestConn_ListAddRemove(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")

	list, err := h.ops.ConnList(ctx(t), reads, ops.ConnListRequest{})
	require.NoError(t, err)
	byName := map[string]ops.ConnInfo{}
	for _, c := range list.Connections {
		byName[c.Name] = c
	}
	require.Equal(t, "password", byName["dev"].Password)
	require.Equal(t, "env DST_PASSWORD", byName["dst"].Password)
	require.True(t, byName["ro"].ReadOnly)
	require.Equal(t, engine.SQLite, byName["file"].Engine)

	added, err := h.ops.ConnAdd(ctx(t), reads, ops.ConnAddRequest{Name: "prod", URL: "mariadb://app@db.example:3306/shop", Secret: "prod", SSH: "deploy@bastion:2222", Tier: ops.Tier{Project: true}})
	require.NoError(t, err)
	require.Equal(t, h.svc.Paths.ProjectConfig(), added.File)
	data, err := h.rt.ReadFile(added.File)
	require.NoError(t, err)
	require.Contains(t, string(data), "secret: prod")
	require.Contains(t, string(data), "port: 2222")

	_, err = h.ops.ConnAdd(ctx(t), reads, ops.ConnAddRequest{Name: "prod", URL: "mariadb://app@db.example/shop", Tier: ops.Tier{Project: true}})
	requireCode(t, err, ops.CodeExists)
	_, err = h.ops.ConnAdd(ctx(t), reads, ops.ConnAddRequest{Name: "half", Engine: "mariadb", Path: "x.db"})
	requireCode(t, err, ops.CodeConfig)
	_, err = h.ops.ConnAdd(ctx(t), reads, ops.ConnAddRequest{Name: "both", URL: "mariadb://a@b/c", Host: "x"})
	requireCode(t, err, ops.CodeInvalid)
	_, err = h.ops.ConnAdd(ctx(t), reads, ops.ConnAddRequest{Name: "two", Engine: "sqlite", Path: "x.db", Tier: ops.Tier{Project: true, Local: true}})
	requireCode(t, err, ops.CodeInvalid)

	list, err = h.ops.ConnList(ctx(t), reads, ops.ConnListRequest{})
	require.NoError(t, err)
	require.Len(t, list.Connections, 6)

	removed, err := h.ops.ConnRemove(ctx(t), reads, ops.ConnRemoveRequest{Name: "prod", Tier: ops.Tier{Project: true}})
	require.NoError(t, err)
	require.Equal(t, added.File, removed.File)
	_, err = h.ops.ConnRemove(ctx(t), reads, ops.ConnRemoveRequest{Name: "prod"})
	requireCode(t, err, ops.CodeNoConnection)
}

func TestConfigShow_HidesPasswords(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	r, err := h.ops.ConfigShow(ctx(t), reads, ops.ConfigShowRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{h.svc.Paths.UserConfig()}, r.Sources)
	data, err := json.Marshal(ops.NewEnvelope(ops.OpConfigShow, r, nil))
	require.NoError(t, err)
	require.NotContains(t, string(data), password)
	require.Contains(t, string(data), "redacted")
}

// editor edits by writing what it is given, one edit per call.
type editor struct {
	h      *harness
	edits  []string
	asked  int
	again  bool
	opened []string
}

func (e *editor) Edit(_ context.Context, path string) error {
	e.opened = append(e.opened, path)
	edit := e.edits[0]
	e.edits = e.edits[1:]
	return os.WriteFile(path, []byte(edit), 0o600) //nolint:gosec // a host path, as an editor gets it
}

func (e *editor) Again(error) bool {
	e.asked++
	return e.again && len(e.edits) > 0
}

func TestConfigEdit(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	path := h.svc.Paths.UserConfig()
	before, err := h.rt.ReadFile(path)
	require.NoError(t, err)

	// An edit that does not validate is kept, and taken up by the next.
	bad := &editor{h: h, edits: []string{"connections:\n  x:\n    engine: oracle\n"}}
	_, err = h.ops.ConfigEdit(ctx(t), reads, ops.ConfigEditRequest{}, bad)
	requireCode(t, err, ops.CodeConfig)
	require.ErrorContains(t, err, "kept in")
	require.Equal(t, 1, bad.asked)
	after, err := h.rt.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))

	good := &editor{h: h, edits: []string{"bad again", string(before) + "backup_dir: elsewhere\n"}, again: true}
	r, err := h.ops.ConfigEdit(ctx(t), reads, ops.ConfigEditRequest{}, good)
	require.NoError(t, err)
	require.True(t, r.Resumed)
	require.True(t, r.Changed)
	after, err = h.rt.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(after), "backup_dir: elsewhere")

	// No change writes nothing.
	same := &editor{h: h, edits: []string{string(after)}}
	r, err = h.ops.ConfigEdit(ctx(t), reads, ops.ConfigEditRequest{}, same)
	require.NoError(t, err)
	require.False(t, r.Changed)
}

func TestEnvelope(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config("")
	_, err := h.ops.Inspect(ctx(t), reads, ops.InspectRequest{Target: "nosuch"})
	env := ops.NewEnvelope(ops.OpInspect, (*ops.InspectResult)(nil), err)
	data, jerr := json.Marshal(env)
	require.NoError(t, jerr)
	var back map[string]any
	require.NoError(t, json.Unmarshal(data, &back))
	require.Equal(t, float64(ops.EnvelopeVersion), back["siphon"])
	require.Equal(t, "inspect", back["op"])
	require.Equal(t, false, back["ok"])
	require.NotContains(t, back, "result")
	e := back["error"].(map[string]any)
	require.Equal(t, "no-such-connection", e["code"])
	require.True(t, strings.Contains(e["message"].(string), "nosuch"))

	env = ops.NewEnvelope(ops.OpPing, &ops.PingResult{}, nil)
	data, _ = json.Marshal(env)
	require.JSONEq(t, `{"siphon":1,"op":"ping","ok":true,"result":{"connections":null}}`, string(data))
}

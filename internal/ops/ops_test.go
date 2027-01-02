package ops_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/internal/ops"
	"github.com/jlrickert/siphon/internal/opstest"
	"github.com/jlrickert/siphon/internal/ssh"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	fakeengine.RunToolIfAsked()
	os.Exit(m.Run())
}

// harness is ops on the fake engines.
type harness struct {
	*opstest.Harness
	*ops.Ops
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := opstest.New(t)
	options := ops.Options{Runtime: h.Runtime}
	opstest.UseFakes(&options)
	o, err := ops.New(options)
	require.NoError(t, err)
	return &harness{h, o}
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return c
}

func requireCode(t *testing.T, err error, code ops.Code) {
	t.Helper()
	var opErr *ops.Error
	require.ErrorAs(t, err, &opErr)
	require.Equal(t, code, opErr.Code, "error: %v", err)
}

func TestPing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())

	r, err := h.Ping(ctx(t), ops.PingRequest{Targets: []string{"dev:shop", "dst"}})
	require.NoError(t, err)
	require.Len(t, r.Connections, 2)
	require.True(t, r.Connections[0].OK)
	require.Equal(t, "dev", r.Connections[0].Target)
	require.Equal(t, "fake 9.9", r.Connections[0].Version)
	require.Equal(t, engine.MariaDB, r.Connections[0].Engine)

	// None is the default connection.
	r, err = h.Ping(ctx(t), ops.PingRequest{})
	require.NoError(t, err)
	require.Equal(t, "", r.Connections[0].Ref)
	require.Equal(t, "dev", r.Connections[0].Target)
}

func TestPing_SaysWhichFailed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	r, err := h.Ping(ctx(t), ops.PingRequest{Targets: []string{"dev", "nosuch", "dev:missing"}})
	requireCode(t, err, ops.CodeSomeFailed)
	require.ErrorContains(t, err, "2 of 3")
	require.True(t, r.Connections[0].OK)
	require.False(t, r.Connections[1].OK)
	require.Equal(t, ops.CodeNoConnection, r.Connections[1].Error.Code)
	require.Equal(t, ops.CodeNoSuchDatabase, r.Connections[2].Error.Code)

	_, err = h.Ping(ctx(t), ops.PingRequest{All: true, Targets: []string{"dev"}})
	requireCode(t, err, ops.CodeInvalid)
}

func TestPing_AllInOrder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r, err := h.Ping(ctx(t), ops.PingRequest{All: true})
	requireCode(t, err, ops.CodeSomeFailed)
	var names []string
	for _, c := range r.Connections {
		names = append(names, c.Ref)
	}
	require.Equal(t, []string{"dev", "dst", "file", "noport", "ro"}, names)

	// Cancelled, every connection still has its answer.
	cancelled, cancel := context.WithCancel(ctx(t))
	cancel()
	r, err = h.Ping(cancelled, ops.PingRequest{All: true})
	requireCode(t, err, ops.CodeSomeFailed)
	for _, c := range r.Connections {
		require.NotNil(t, c.Error, c.Ref)
	}
}

func TestInspect(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())

	r, err := h.Inspect(ctx(t), ops.InspectRequest{Target: "dev:shop"})
	require.NoError(t, err)
	require.Equal(t, "shop", r.Database)
	require.Len(t, r.Inventory.Tables, 4)

	r, err = h.Inspect(ctx(t), ops.InspectRequest{Target: "dev"})
	require.NoError(t, err)
	require.Len(t, r.Databases, 1)
}

func TestQuery(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())

	r, err := h.Query(ctx(t), ops.QueryRequest{Target: "ro:shop", SQL: "SELECT COUNT(*) FROM customers"})
	require.NoError(t, err)
	require.True(t, r.ReadOnly)
	require.Equal(t, [][]string{{"50"}}, r.Rows)

	_, err = h.Query(ctx(t), ops.QueryRequest{Target: "dev:shop", SQL: "DELETE FROM customers", ReadOnly: true})
	requireCode(t, err, ops.CodeReadOnly)
	_, err = h.Query(ctx(t), ops.QueryRequest{Target: "ro:shop", SQL: "DELETE FROM customers"})
	requireCode(t, err, ops.CodeReadOnly)
	require.Equal(t, 50, h.Rows("shop", "customers"))

	r, err = h.Query(ctx(t), ops.QueryRequest{Target: "dev:shop", SQL: "DELETE FROM customers WHERE id > 10"})
	require.NoError(t, err)
	require.False(t, r.ReadOnly)
	require.Equal(t, int64(40), r.Affected)
	require.Equal(t, 10, h.Rows("shop", "customers"))

	_, err = h.Query(ctx(t), ops.QueryRequest{Target: "dev:shop", SQL: "SELECT 1", MaxRows: -1})
	requireCode(t, err, ops.CodeInvalid)
	_, err = h.Query(ctx(t), ops.QueryRequest{Target: "dev:shop"})
	requireCode(t, err, ops.CodeInvalid)
}

func TestTransfer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())

	var events []engine.Event
	onEvent := func(e engine.Event) { events = append(events, e) }
	// A server named without a database takes the source's name.
	_, err := h.Transfer(ctx(t), ops.TransferRequest{From: "dev:shop", To: "dst", CreateDatabase: true}, onEvent)
	requireCode(t, err, ops.CodeSameDatabase)

	r, err := h.Transfer(ctx(t), ops.TransferRequest{From: "dev:shop", To: "dst:copy", CreateDatabase: true}, onEvent)
	require.NoError(t, err)
	require.False(t, r.DryRun)
	require.Equal(t, "dev", r.From)
	require.Equal(t, "dst", r.To)
	require.NotEmpty(t, r.Steps)
	require.Empty(t, r.Failed())
	require.Positive(t, r.Bytes)
	require.Nil(t, r.Recovery, "nothing to lose in a new database")
	require.NotEmpty(t, events)
	require.Equal(t, 400, h.Rows("copy", "orders"))

	// Again: what copy holds is replaced, and not backed up.
	again := ops.TransferRequest{From: "dev:shop", To: "dst:copy", Selection: ops.Selection{Tables: []string{"orders"}}}
	r, err = h.Transfer(ctx(t), again, onEvent)
	require.NoError(t, err)
	require.Nil(t, r.Recovery)
	list, err := h.BackupList(ctx(t), ops.BackupListRequest{})
	require.NoError(t, err)
	require.Empty(t, list.Backups)

	// Asked for, a backup goes into the backup directory first.
	again.BackupFirst = true
	r, err = h.Transfer(ctx(t), again, onEvent)
	require.NoError(t, err)
	require.NotNil(t, r.Recovery)
	require.True(t, r.Recovery.Taken)
	root := filepath.Join(h.Paths.DataRoot, "backups")
	require.Equal(t, filepath.Join(root, "recovery-dst-copy-2026-12-21-10-30-15"), r.Recovery.Dir)
	list, err = h.BackupList(ctx(t), ops.BackupListRequest{})
	require.NoError(t, err)
	require.Len(t, list.Backups, 1)
	require.Equal(t, 1, list.Backups[0].Tables)

	// A second one, at the same time, takes a name of its own.
	r, err = h.Transfer(ctx(t), again, nil)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "recovery-dst-copy-2026-12-21-10-30-15-2"), r.Recovery.Dir)

	// Rows that are only added replace nothing.
	again.Append, again.DryRun = true, true
	r, err = h.Transfer(ctx(t), again, nil)
	require.NoError(t, err)
	require.Nil(t, r.Recovery)
}

func TestTransfer_ADryRunWritesNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	h.Server.Put("copy", fakeengine.NewDB())
	r, err := h.Transfer(ctx(t), ops.TransferRequest{From: "dev:shop", To: "dst:copy", DryRun: true}, nil)
	require.NoError(t, err)
	require.True(t, r.DryRun)
	require.NotEmpty(t, r.Plan)
	require.Empty(t, r.Steps)
	db, _ := h.Server.Get("copy")
	require.True(t, db.IsEmpty())
}

func TestTransfer_ServerTakesTheSourcesName(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Configure("  other: {engine: mariadb, host: 127.0.0.1, port: 1, user: app, databases: [app_*]}\n")
	h.Server.Put("shop", fakeengine.Shop())
	_, err := h.Transfer(ctx(t), ops.TransferRequest{From: "dev:shop", To: "other", DryRun: true}, nil)
	requireCode(t, err, ops.CodeDatabaseNotAllowed)
	require.ErrorContains(t, err, "would take the source's database, shop")
}

func TestTransfer_IntoAFile(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())

	r, err := h.Transfer(ctx(t), ops.TransferRequest{From: "dev:shop", To: "out/shop.sql.gz"}, nil)
	require.NoError(t, err)
	require.Equal(t, "out/shop.sql.gz", r.To)
	require.Nil(t, r.Recovery)
	_, err = h.Runtime.Stat("out/shop.sql.gz", false)
	require.NoError(t, err)

	_, err = h.Transfer(ctx(t), ops.TransferRequest{From: "dev:shop", To: "out/x.sql", ToSSH: "bastion"}, nil)
	requireCode(t, err, ops.CodeInvalid)
	// A database file is one whatever its name ends in.
	_, err = h.Transfer(ctx(t), ops.TransferRequest{From: "dev:shop", To: "sqlite:x.sql"}, nil)
	requireCode(t, err, ops.CodeUnsupported)
	require.ErrorContains(t, err, "sqlite")
}

func TestTransfer_Options(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	h.Server.Put("copy", fakeengine.NewDB())
	dry := func(req ops.TransferRequest) error {
		req.From, req.To, req.DryRun = "dev:shop", "dst:copy", true
		_, err := h.Transfer(ctx(t), req, nil)
		return err
	}
	for name, tc := range map[string]struct {
		req  ops.TransferRequest
		code ops.Code
	}{
		"no rows and only rows":     {ops.TransferRequest{StructureOnly: true, DataOnly: true}, ops.CodeInvalid},
		"replaced and added to":     {ops.TransferRequest{DataOnly: true, Append: true}, ops.CodeInvalid},
		"snapshot and lock":         {ops.TransferRequest{Snapshot: true, Lock: true}, ops.CodeInvalid},
		"snapshot and chunks":       {ops.TransferRequest{Snapshot: true, ChunkRows: 10}, ops.CodeInvalid},
		"chunks below never":        {ops.TransferRequest{ChunkRows: -2}, ops.CodeInvalid},
		"on_error":                  {ops.TransferRequest{OnError: "maybe"}, ops.CodeInvalid},
		"only and tables":           {ops.TransferRequest{Selection: ops.Selection{Only: []string{"views"}, Tables: []string{"orders"}}}, ops.CodeInvalid},
		"included and skipped":      {ops.TransferRequest{Selection: ops.Selection{Include: []string{"views"}, Skip: []string{"views"}}}, ops.CodeInvalid},
		"not a kind":                {ops.TransferRequest{Selection: ops.Selection{Include: []string{"tables"}}}, ops.CodeInvalid},
		"not a group":               {ops.TransferRequest{Selection: ops.Selection{Groups: []string{"nosuch"}}}, ops.CodeNoGroup},
		"not a time":                {ops.TransferRequest{Selection: ops.Selection{Since: "yesterday", TimeColumn: []string{"created_at"}}}, ops.CodeInvalid},
		"no table to a time column": {ops.TransferRequest{Selection: ops.Selection{TimeColumn: []string{"=x"}}}, ops.CodeInvalid},
		"two time columns":          {ops.TransferRequest{Selection: ops.Selection{TimeColumn: []string{"a", "b"}}}, ops.CodeInvalid},
		"an empty condition":        {ops.TransferRequest{Selection: ops.Selection{Where: map[string]string{"orders": " "}}}, ops.CodeInvalid},
	} {
		require.Error(t, dry(tc.req), name)
		requireCode(t, dry(tc.req), tc.code)
	}
	require.NoError(t, dry(ops.TransferRequest{Snapshot: true}))
	require.NoError(t, dry(ops.TransferRequest{ChunkRows: -1, OnError: "continue", Jobs: 2}))
	require.NoError(t, dry(ops.TransferRequest{Selection: ops.Selection{Only: []string{"views", "routines"}}}))

	// Rows since a date, by a time column.
	r, err := h.Transfer(ctx(t), ops.TransferRequest{
		From: "dev:shop", To: "dst:copy",
		Selection: ops.Selection{Tables: []string{"orders"}, Since: "2025-12-01", TimeColumn: []string{"orders=created_at"}},
	}, nil)
	require.NoError(t, err)
	require.Less(t, h.Rows("copy", "orders"), 400)
	require.Positive(t, h.Rows("copy", "orders"))
	require.NotEmpty(t, r.Notices)
}

func TestTransfer_Profile(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Configure(`table_groups:
  sales:
    tables: [orders, order_items]
transfers:
  nightly:
    from: dev:shop
    to: dst:copy
    groups: [sales]
    data_only: true
    limit: 5
    on_error: continue
  views: {from: dev:shop, to: dst:copy, only: [views], lock: true}
  broken:
    from: dev:shop
    tables: [orders]
    form: oops
`)
	h.Server.Put("shop", fakeengine.Shop())
	h.Server.Put("copy", fakeengine.Shop())
	h.Server.Put("other", fakeengine.Shop())

	plan := func(req ops.TransferRequest) (tables map[string]bool, phases map[string]bool) {
		t.Helper()
		req.DryRun = true
		r, err := h.Transfer(ctx(t), req, nil)
		require.NoError(t, err)
		require.Equal(t, "dev", r.From)
		require.Equal(t, "dst", r.To)
		tables, phases = map[string]bool{}, map[string]bool{}
		for _, s := range r.Plan {
			tables[s.Covers.Table], phases[string(s.Phase)] = true, true
		}
		return tables, phases
	}
	tables, phases := plan(ops.TransferRequest{Profile: "nightly"})
	require.Equal(t, map[string]bool{"orders": true, "order_items": true}, tables, "the group's tables only")
	require.NotContains(t, phases, "schema")

	// What the request gives wins; a group and tables add up.
	tables, _ = plan(ops.TransferRequest{Profile: "nightly", To: "dst:other", Selection: ops.Selection{Tables: []string{"customers"}}})
	require.True(t, tables["customers"])
	require.True(t, tables["orders"])

	// So does a key given as its zero value, when Given says so.
	_, phases = plan(ops.TransferRequest{Profile: "nightly", Given: []string{"data_only"}})
	require.Contains(t, phases, "schema")

	// What it gives takes the place of what it rules out: rows only, and the
	// rows' filters, for definitions only.
	_, phases = plan(ops.TransferRequest{Profile: "nightly", StructureOnly: true})
	require.Contains(t, phases, "schema")
	require.NotContains(t, phases, "data")
	tables, _ = plan(ops.TransferRequest{Profile: "views", Snapshot: true, Selection: ops.Selection{Tables: []string{"orders"}}})
	require.Len(t, tables, 1)

	// What would let more through than the profile does is still refused.
	_, err := h.Transfer(ctx(t), ops.TransferRequest{Profile: "views", DryRun: true, Selection: ops.Selection{Include: []string{"routines"}}}, nil)
	requireCode(t, err, ops.CodeInvalid)

	_, err = h.Transfer(ctx(t), ops.TransferRequest{Profile: "broken", DryRun: true}, nil)
	requireCode(t, err, ops.CodeConfig)
	require.ErrorContains(t, err, "form")
	_, err = h.Transfer(ctx(t), ops.TransferRequest{Profile: "nosuch", DryRun: true}, nil)
	requireCode(t, err, ops.CodeNoProfile)
	require.ErrorContains(t, err, "broken, nightly, views")
	require.Equal(t, []string{"broken", "nightly", "views"}, h.ProfileNames())
	require.Equal(t, []string{"sales"}, h.GroupNames())
}

func TestBackup_ListVerifyExtractRestore(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())

	dry, err := h.Backup(ctx(t), ops.BackupRequest{From: "dev:shop", DryRun: true}, nil)
	require.NoError(t, err)
	require.True(t, dry.DryRun)
	require.Equal(t, filepath.Join(h.Paths.DataRoot, "backups", "dev-shop-2026-12-21-10-30-15"), dry.Dir)
	_, err = h.Runtime.Stat(dry.Dir, false)
	require.Error(t, err, "a dry run makes nothing")

	b, err := h.Backup(ctx(t), ops.BackupRequest{From: "dev:shop"}, nil)
	require.NoError(t, err)
	require.Equal(t, 4, b.Backup.Tables)
	require.False(t, b.Backup.Partial)

	named, err := h.Backup(ctx(t), ops.BackupRequest{From: "dev:shop", Name: "before", Compress: "gzip", Selection: ops.Selection{Tables: []string{"orders"}}}, nil)
	require.NoError(t, err)
	require.True(t, named.Backup.Partial)
	for name, want := range map[string]ops.Code{"a/b": ops.CodeInvalid, "..": ops.CodeInvalid, "before": ops.CodeBackupExists} {
		_, err = h.Backup(ctx(t), ops.BackupRequest{From: "dev:shop", Name: name}, nil)
		requireCode(t, err, want)
	}
	_, err = h.Backup(ctx(t), ops.BackupRequest{From: "dev:shop", Compress: "lz4"}, nil)
	requireCode(t, err, ops.CodeInvalid)

	list, err := h.BackupList(ctx(t), ops.BackupListRequest{})
	require.NoError(t, err)
	require.Len(t, list.Backups, 2)
	require.ElementsMatch(t, []string{"before", "dev-shop-2026-12-21-10-30-15"}, h.BackupNames(ctx(t)))
	_, err = h.BackupList(ctx(t), ops.BackupListRequest{Dir: "nowhere"})
	requireCode(t, err, ops.CodeNotFound)

	v, err := h.BackupVerify(ctx(t), ops.BackupVerifyRequest{Backup: "before"})
	require.NoError(t, err)
	require.Equal(t, 1, v.Tables)
	_, err = h.BackupVerify(ctx(t), ops.BackupVerifyRequest{Backup: "nosuch"})
	requireCode(t, err, ops.CodeNoSuchBackup)

	h.Server.Put("restored", fakeengine.NewDB())
	into := ops.RestoreRequest{From: "before", To: "dst:restored", DryRun: true}
	plan, err := h.Restore(ctx(t), into, nil)
	require.NoError(t, err)
	require.True(t, plan.DryRun)
	require.Equal(t, siphon.NoticeBackupPartial, plan.Notices[0].Code)

	into.DryRun = false
	r, err := h.Restore(ctx(t), into, nil)
	require.NoError(t, err)
	require.Empty(t, r.Failed())
	require.Equal(t, 400, h.Rows("restored", "orders"))
	_, err = h.Restore(ctx(t), into, nil)
	requireCode(t, err, ops.CodeNotEmpty)
	require.ErrorContains(t, err, "--force")
	into.Force = true
	_, err = h.Restore(ctx(t), into, nil)
	require.NoError(t, err)

	// A path is a backup's directory, wherever it is.
	_, err = h.Restore(ctx(t), ops.RestoreRequest{From: b.Dir, To: "dst:whole", CreateDatabase: true}, nil)
	require.NoError(t, err)
	require.Equal(t, 50, h.Rows("whole", "customers"))
}

func TestBackupExtract(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Server.Put("shop", fakeengine.Shop())
	b, err := h.Backup(ctx(t), ops.BackupRequest{From: "dev:shop", Name: "b"}, nil)
	require.NoError(t, err)

	var out bytes.Buffer
	x, err := h.BackupExtract(ctx(t), ops.BackupExtractRequest{Backup: "b"}, &out)
	require.NoError(t, err)
	require.Equal(t, int64(out.Len()), x.Bytes)
	require.Contains(t, out.String(), "orders")
	h.Write("b.sql", "what was there before")
	_, err = h.BackupExtract(ctx(t), ops.BackupExtractRequest{Backup: "b", Output: "b.sql"}, nil)
	require.NoError(t, err)
	require.Equal(t, out.String(), h.Read("b.sql"))

	// One that is not whole leaves the file as it was.
	units, err := h.Runtime.ReadDir(filepath.Join(b.Dir, "units"))
	require.NoError(t, err)
	h.Write(filepath.Join(b.Dir, "units", units[0].Name()), "tampered")
	h.Write("b.sql", "what was there before")
	_, err = h.BackupExtract(ctx(t), ops.BackupExtractRequest{Backup: "b", Output: "b.sql"}, nil)
	requireCode(t, err, ops.CodeCorrupt)
	require.Equal(t, "what was there before", h.Read("b.sql"))
	_, err = h.Runtime.Stat("b.sql.partial", false)
	require.Error(t, err)
}

func TestBackup_NameFormat(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Configure("backup_dir: saved\nbackup_name_format: \"{{.Engine}}/{{.Database}} at {{.Date}}\"\n")
	h.Server.Put("shop", fakeengine.Shop())
	r, err := h.Backup(ctx(t), ops.BackupRequest{From: "dev:shop", DryRun: true}, nil)
	require.NoError(t, err)
	require.Equal(t, "mariadb_shop_at_2026-12-21", filepath.Base(r.Dir))
	require.Equal(t, "saved", filepath.Base(filepath.Dir(r.Dir)))

	h.Configure("backup_name_format: \"{{.Nope}}\"\n")
	_, err = h.Backup(ctx(t), ops.BackupRequest{From: "dev:shop", DryRun: true}, nil)
	require.ErrorContains(t, err, "backup_name_format")
}

func TestConn_ListAddRemove(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.Configure("  far: {engine: mariadb, host: db, ssh: {host: bastion, user: me, port: 2222}, password_command: [pass, far]}\n")
	require.Equal(t, []string{"dev", "dst", "far", "file", "noport", "ro"}, h.ConnectionNames())

	list := func() map[string]ops.ConnInfo {
		r, err := h.ConnList(ctx(t), ops.ConnListRequest{})
		require.NoError(t, err)
		byName := map[string]ops.ConnInfo{}
		for _, c := range r.Connections {
			byName[c.Name] = c
		}
		return byName
	}
	byName := list()
	require.Equal(t, "password", byName["dev"].Password)
	require.Equal(t, "env DST_PASSWORD", byName["dst"].Password)
	require.Equal(t, "command", byName["far"].Password)
	require.Equal(t, "me@bastion:2222", byName["far"].SSH)
	require.True(t, byName["ro"].ReadOnly)
	require.Equal(t, engine.SQLite, byName["file"].Engine)
	require.Equal(t, "db.invalid:7", byName["noport"].Address, "the engine's port")

	project := ops.Tier{Project: true}
	added, err := h.ConnAdd(ctx(t), ops.ConnAddRequest{
		Name: "prod", URL: "mariadb://app@db.example:3306/shop",
		Reach: ops.Reach{PasswordEnv: "PROD_PW", SSH: "deploy@bastion:2222"}, Tier: project,
	})
	require.NoError(t, err)
	require.Equal(t, h.Paths.ProjectConfig(), added.File)
	require.Contains(t, h.Read(added.File), "password_env: PROD_PW")
	require.Contains(t, h.Read(added.File), "port: 2222")

	for name, tc := range map[string]struct {
		req  ops.ConnAddRequest
		code ops.Code
	}{
		"there already":                  {ops.ConnAddRequest{Name: "prod", URL: "mariadb://app@db.example/shop", Tier: project}, ops.CodeExists},
		"incomplete":                     {ops.ConnAddRequest{Name: "half", Engine: "mariadb", Path: "x.db"}, ops.CodeConfig},
		"completed only by another file": {ops.ConnAddRequest{Name: "dev", Database: "x", Tier: project}, ops.CodeConfig},
		"a url and fields":               {ops.ConnAddRequest{Name: "both", URL: "mariadb://a@b/c", Host: "x"}, ops.CodeConfig},
		"two files":                      {ops.ConnAddRequest{Name: "two", Engine: "sqlite", Path: "x.db", Tier: ops.Tier{Project: true, Local: true}}, ops.CodeInvalid},
		"no name":                        {ops.ConnAddRequest{Engine: "sqlite", Path: "x.db"}, ops.CodeConfig},
	} {
		_, err = h.ConnAdd(ctx(t), tc.req)
		require.Error(t, err, name)
		requireCode(t, err, tc.code)
	}
	require.Len(t, list(), 7)

	removed, err := h.ConnRemove(ctx(t), ops.ConnRemoveRequest{Name: "prod", Tier: project})
	require.NoError(t, err)
	require.Equal(t, added.File, removed.File)
	_, err = h.ConnRemove(ctx(t), ops.ConnRemoveRequest{Name: "prod"})
	requireCode(t, err, ops.CodeNoConnection)
}

func TestConfigShow_HidesPasswords(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r, err := h.ConfigShow(ctx(t), ops.ConfigShowRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{h.Paths.UserConfig()}, r.Sources)
	data, err := json.Marshal(ops.NewEnvelope(ops.OpConfigShow, r, nil))
	require.NoError(t, err)
	require.NotContains(t, string(data), opstest.Password)
	require.Contains(t, string(data), "redacted")
}

// editor edits by writing what it is given, one edit per call.
type editor struct {
	edits []string
	asked int
	// during happens while the file is open.
	during func()
}

func (e *editor) Edit(_ context.Context, path string) error {
	edit := e.edits[0]
	e.edits = e.edits[1:]
	if e.during != nil {
		e.during()
	}
	return os.WriteFile(path, []byte(edit), 0o600)
}

func (e *editor) Again(error) bool {
	e.asked++
	return len(e.edits) > 0
}

func TestConfigEdit(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	path := h.Paths.UserConfig()
	before := h.Read(path)

	// An edit that does not validate is kept, and taken up by the next.
	bad := &editor{edits: []string{"connections:\n  x:\n    engine: oracle\n"}}
	_, err := h.ConfigEdit(ctx(t), ops.ConfigEditRequest{}, bad)
	requireCode(t, err, ops.CodeConfig)
	require.ErrorContains(t, err, "kept in")
	require.Equal(t, 1, bad.asked)
	require.Equal(t, before, h.Read(path))

	good := &editor{edits: []string{"bad again", before + "backup_dir: elsewhere\n"}}
	r, err := h.ConfigEdit(ctx(t), ops.ConfigEditRequest{}, good)
	require.NoError(t, err)
	require.True(t, r.Resumed)
	require.True(t, r.Changed)
	after := h.Read(path)
	require.Contains(t, after, "backup_dir: elsewhere")

	// No change writes nothing, and keeps nothing.
	r, err = h.ConfigEdit(ctx(t), ops.ConfigEditRequest{}, &editor{edits: []string{after}})
	require.NoError(t, err)
	require.False(t, r.Changed)
	require.False(t, r.Resumed)
	kept, err := h.Runtime.ReadDir(filepath.Join(h.Paths.StateRoot, "edit"))
	require.NoError(t, err)
	require.Empty(t, kept)

	// A file that is not there yet is made.
	r, err = h.ConfigEdit(ctx(t), ops.ConfigEditRequest{Tier: ops.Tier{Local: true}}, &editor{edits: []string{"default_connection: dst\n"}})
	require.NoError(t, err)
	require.Equal(t, "default_connection: dst\n", h.Read(r.File))
}

// What was written to the file after an edit was begun is never lost to it.
func TestConfigEdit_NeverReplacesLaterChanges(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	path := h.Paths.UserConfig()
	before := h.Read(path)
	later := before + "backup_dir: later\n"

	// Changed while the editor is open.
	during := &editor{edits: []string{before + "backup_dir: mine\n"}, during: func() { h.Write(path, later) }}
	_, err := h.ConfigEdit(ctx(t), ops.ConfigEditRequest{}, during)
	requireCode(t, err, ops.CodeEditConflict)
	require.Equal(t, later, h.Read(path))

	// The edit that was kept is not taken up over it either.
	unused := &editor{edits: []string{"never opened"}}
	_, err = h.ConfigEdit(ctx(t), ops.ConfigEditRequest{}, unused)
	requireCode(t, err, ops.CodeEditConflict)
	require.ErrorContains(t, err, "kept in")
	require.Len(t, unused.edits, 1)
	require.Equal(t, later, h.Read(path))
}

func TestEnvelope(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	r, err := h.Inspect(ctx(t), ops.InspectRequest{Target: "nosuch"})
	require.Error(t, err)
	data, jerr := json.Marshal(ops.NewEnvelope(ops.OpInspect, r, err))
	require.NoError(t, jerr)
	require.JSONEq(t, fmt.Sprintf(`{"siphon":1,"op":"inspect","ok":false,"error":{"code":"no-such-connection","op":"inspect","message":%q}}`, err), string(data))

	data, _ = json.Marshal(ops.NewEnvelope(ops.OpPing, &ops.PingResult{}, nil))
	require.JSONEq(t, `{"siphon":1,"op":"ping","ok":true,"result":{"connections":null}}`, string(data))
}

func TestCodeOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want ops.Code
	}{
		{nil, ""},
		{errors.New("x"), ops.CodeInternal},
		{fmt.Errorf("a: %w", connect.ErrSSH), ops.CodeSSH},
		{fmt.Errorf("a: %w", ssh.ErrClosed), ops.CodeSSH},
		{fmt.Errorf("%w: %w", siphon.ErrTransferFailed, context.Canceled), ops.CodeTransferFailed},
		{fmt.Errorf("a: %w", context.Canceled), ops.CodeCanceled},
		{siphon.ErrDestinationChanged, ops.CodeDestinationChanged},
	} {
		require.Equal(t, tc.want, ops.CodeOf(tc.err), "%v", tc.err)
	}
}

package siphon

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/stretchr/testify/require"
)

func testManifest() *archive.Manifest {
	unit := func(phase engine.Phase, kind engine.CoverKind, table string, chunk int) archive.Unit {
		return archive.Unit{Phase: phase, Covers: engine.Coverage{Kind: kind, Table: object(table)}, Chunk: chunk, Bytes: 10}
	}
	return &archive.Manifest{
		Engine: fakeengine.Kind,
		Tables: []engine.Object{{Name: "customers"}, {Name: "events"}, {Schema: "audit", Name: "log"}, {Name: "orders"}},
		Units: []archive.Unit{
			unit("schema", engine.CoverTable, "customers", 0), unit("schema", engine.CoverTable, "events", 0),
			unit("schema", engine.CoverTable, "audit.log", 0), unit("schema", engine.CoverTable, "orders", 0),
			unit("data", engine.CoverTable, "customers", 0), unit("data", engine.CoverTable, "events", 1),
			unit("data", engine.CoverTable, "events", 2), unit("data", engine.CoverTable, "audit.log", 0),
			unit("data", engine.CoverTable, "orders", 0),
			unit("triggers", engine.CoverTriggers, "orders", 0),
			unit("routines", engine.CoverRoutines, "", 0),
			unit("events", engine.CoverEvents, "", 0),
			unit("views", engine.CoverViews, "", 0),
		},
	}
}

// object is the object a test writes as schema.name or name.
func object(name string) engine.Object {
	if schema, bare, ok := strings.Cut(name, "."); ok {
		return engine.Object{Schema: schema, Name: bare}
	}
	return engine.Object{Name: name}
}

func unitNames(units []archive.Unit) []string {
	var names []string
	for _, unit := range units {
		names = append(names, unit.Name())
	}
	return names
}

func TestRestoreUnits_Whole(t *testing.T) {
	t.Parallel()
	m := testManifest()
	for _, sel := range []Selection{nil, Objects{}, Objects{Views: IncludeYes, Routines: IncludeYes}} {
		units, _, err := restoreUnits(m, sel)
		require.NoError(t, err)
		require.Equal(t, m.Units, units)
	}
}

func TestRestoreUnits_Tables(t *testing.T) {
	t.Parallel()
	// Naming tables leaves out what belongs to no one table. The table
	// called "events" is not the events.
	units, _, err := restoreUnits(testManifest(), Objects{Tables: []string{"events", "ord*"}})
	require.NoError(t, err)
	require.Equal(t, []string{
		"schema events", "schema orders", "data events#1", "data events#2", "data orders", "triggers orders",
	}, unitNames(units))

	// A bare name matches in every schema, and a qualified one in its own.
	units, _, err = restoreUnits(testManifest(), Objects{Tables: []string{"log"}})
	require.NoError(t, err)
	require.Equal(t, []string{"schema audit.log", "data audit.log"}, unitNames(units))
	units, _, err = restoreUnits(testManifest(), Objects{Tables: []string{"audit.log"}})
	require.NoError(t, err)
	require.Equal(t, []string{"schema audit.log", "data audit.log"}, unitNames(units))

	// Excluding alone keeps the rest, kinds of object included.
	units, _, err = restoreUnits(testManifest(), Objects{Exclude: []string{"events", "log"}})
	require.NoError(t, err)
	require.Equal(t, []string{
		"schema customers", "schema orders", "data customers", "data orders", "triggers orders", "routines", "events", "views",
	}, unitNames(units))

	// Kinds asked for come with the tables; kinds refused go.
	units, _, err = restoreUnits(testManifest(), Objects{Tables: []string{"orders"}, Views: IncludeYes, Triggers: IncludeNo})
	require.NoError(t, err)
	require.Equal(t, []string{"schema orders", "data orders", "views"}, unitNames(units))
	units, _, err = restoreUnits(testManifest(), Objects{Routines: IncludeNo, Events: IncludeNo, Views: IncludeNo})
	require.NoError(t, err)
	require.Len(t, units, 10)
}

func TestRestoreUnits_Only(t *testing.T) {
	t.Parallel()
	// The table called "events" is not the events.
	units, _, err := restoreUnits(testManifest(), Only{Kinds: []ObjectKind{KindViews, KindEvents}})
	require.NoError(t, err)
	require.Equal(t, []string{"events", "views"}, unitNames(units))

	units, _, err = restoreUnits(testManifest(), Only{Kinds: []ObjectKind{KindTriggers}})
	require.NoError(t, err)
	require.Equal(t, []string{"triggers orders"}, unitNames(units))

	_, _, err = restoreUnits(testManifest(), Only{Kinds: []ObjectKind{KindTriggers}, Exclude: []string{"orders"}})
	require.ErrorIs(t, err, ErrNoSuchObject)
	_, _, err = restoreUnits(testManifest(), Only{Kinds: []ObjectKind{KindViews}, Exclude: []string{"v"}})
	require.ErrorIs(t, err, ErrInvalidRequest)
	_, _, err = restoreUnits(testManifest(), Only{Kinds: []ObjectKind{"planets"}})
	require.ErrorIs(t, err, ErrInvalidRequest)

	m := testManifest()
	m.Units = m.Units[:len(m.Units)-1]
	_, _, err = restoreUnits(m, Only{Kinds: []ObjectKind{KindViews}})
	require.ErrorIs(t, err, ErrNoSuchObject)
	require.ErrorContains(t, err, "nothing in the backup matches")
}

// Triggers on a view follow the views, and those on a table the backup does
// not hold are kept unless they are excluded.
func TestRestoreUnits_TriggersOfViews(t *testing.T) {
	t.Parallel()
	m := testManifest()
	m.Units = append(m.Units, archive.Unit{Phase: "triggers", Covers: engine.Coverage{Kind: engine.CoverTriggers, Table: object("totals")}})
	for _, tt := range []struct {
		sel  Selection
		want bool
	}{
		{Objects{Exclude: []string{"events"}}, true},
		{Objects{Events: IncludeNo}, true},
		{Objects{Tables: []string{"orders"}, Views: IncludeYes}, true},
		{Objects{Tables: []string{"orders"}}, false},
		{Objects{Views: IncludeNo}, false},
		{Objects{Exclude: []string{"totals"}}, false},
		{Objects{Triggers: IncludeNo}, false},
	} {
		units, _, err := restoreUnits(m, tt.sel)
		require.NoError(t, err)
		require.Equal(t, tt.want, slices.Contains(unitNames(units), "triggers totals"), "%+v", tt.sel)
	}
}

func TestRestoreUnits_ExcludesNothing(t *testing.T) {
	t.Parallel()
	_, notices, err := restoreUnits(testManifest(), Objects{Exclude: []string{"events", "ordrs"}})
	require.NoError(t, err)
	require.Len(t, notices, 1)
	require.Equal(t, NoticeExcludesNothing, notices[0].Code)
	require.Equal(t, "ordrs", notices[0].Subject)
}

func TestRestoreUnits_Errors(t *testing.T) {
	t.Parallel()
	_, _, err := restoreUnits(testManifest(), Objects{Tables: []string{"nope"}})
	require.ErrorIs(t, err, ErrNoSuchObject)
	require.ErrorContains(t, err, "the backup has no table matching nope")
	_, _, err = restoreUnits(testManifest(), Objects{Tables: []string{"/(/"}})
	require.ErrorIs(t, err, ErrInvalidRequest)
	_, _, err = restoreUnits(testManifest(), Objects{Tables: []string{"orders"}, Exclude: []string{"orders"}})
	require.ErrorContains(t, err, "nothing in the backup matches")
	_, _, err = restoreUnits(testManifest(), exactly{})
	require.ErrorIs(t, err, ErrInvalidRequest)
}

// A snapshot cannot be taken apart, and definitions that are together only by
// their engine.
func TestRestoreUnits_WholeOnly(t *testing.T) {
	t.Parallel()
	m := testManifest()
	m.Units[0] = archive.Unit{Phase: "definitions", Covers: engine.Coverage{Kind: engine.CoverAll}}
	c := checkingClient(t)
	fake, err := c.Engine(fakeengine.Kind)
	require.NoError(t, err)

	units, _, err := restoreUnits(m, nil)
	require.NoError(t, err)
	require.Equal(t, m.Units, units)
	divided, err := dividedTables(m, units, nil)
	require.NoError(t, err)
	require.Nil(t, divided)
	for _, sel := range []Objects{{Tables: []string{"orders"}}, {Exclude: []string{"events"}}, {Views: IncludeNo}} {
		units, _, err := restoreUnits(m, sel)
		require.NoError(t, err)
		require.Equal(t, "definitions", unitNames(units)[0])
		divided, err := dividedTables(m, units, sel)
		require.NoError(t, err)
		require.Equal(t, slices.Contains(sel.Exclude, "events") || len(sel.Tables) > 0, !divided[object("events")])
		_, _, err = c.divide("/nowhere", m, nil, units, divided, sel, fake)
		require.ErrorIs(t, err, ErrRestoreWhole, "%#v", sel)
	}
	_, _, err = restoreUnits(m, Only{Kinds: []ObjectKind{KindViews}})
	require.ErrorIs(t, err, ErrRestoreWhole)
	_, _, err = restoreUnits(m, Objects{Tables: []string{"orders"}, Exclude: []string{"orders"}})
	require.ErrorIs(t, err, ErrNoSuchObject)

	snapshot := &archive.Manifest{
		Engine: fakeengine.Kind, Snapshot: true, Tables: []engine.Object{{Name: "orders"}},
		Units: []archive.Unit{{Phase: "snapshot", Covers: engine.Coverage{Kind: engine.CoverAll}}},
	}
	_, _, err = restoreUnits(snapshot, Objects{Tables: []string{"orders"}})
	require.ErrorIs(t, err, ErrRestoreWhole)
	require.ErrorContains(t, err, "is one snapshot")
}

// A partition goes with its table.
func TestRestoreUnits_Partitions(t *testing.T) {
	t.Parallel()
	m := testManifest()
	m.Parents = map[string][]engine.Object{"events": {{Name: "orders"}}}
	units, _, err := restoreUnits(m, Objects{Tables: []string{"orders"}, Triggers: IncludeNo})
	require.NoError(t, err)
	require.Equal(t, []string{"schema events", "schema orders", "data events#1", "data events#2", "data orders"}, unitNames(units))
	units, _, err = restoreUnits(m, Objects{Exclude: []string{"orders"}, Views: IncludeNo, Routines: IncludeNo, Events: IncludeNo})
	require.NoError(t, err)
	require.Equal(t, []string{"schema customers", "schema audit.log", "data customers", "data audit.log"}, unitNames(units))
}

func TestPartialText(t *testing.T) {
	t.Parallel()
	m := &archive.Manifest{Tables: []engine.Object{{Name: "a"}, {Schema: "s", Name: "b"}, {Name: "c"}}}
	require.Equal(t, "the backup is partial: it holds 3 tables", partialText(m))
	m.Filters = map[string]archive.Filter{"c": {Limit: 5}, "s.b": {Where: "x"}}
	require.Equal(t, "the backup is partial: it holds 3 tables, with only some of the rows of: s.b, c", partialText(m))
}

func TestCheckBackup(t *testing.T) {
	t.Parallel()
	c := checkingClient(t)
	src := engine.Target{Name: "src", Kind: fakeengine.Kind, Address: engine.Address{Host: "a"}, Database: "shop"}
	check := func(req BackupRequest) error {
		if req.From.Kind == "" {
			req.From = src
		}
		if req.Dir == "" {
			req.Dir = "/backups/new"
		}
		_, err := c.checkBackup(&req)
		return err
	}
	require.NoError(t, check(BackupRequest{}))
	require.NoError(t, c.rt.Mkdir("/backups/there", 0o700, true))
	require.ErrorIs(t, check(BackupRequest{Dir: "/backups/there"}), ErrBackupExists)
	require.ErrorIs(t, check(BackupRequest{Compression: "xz"}), ErrInvalidRequest)
	require.ErrorIs(t, check(BackupRequest{Jobs: -1}), ErrInvalidRequest)
	server := src
	server.Database = ""
	require.ErrorIs(t, check(BackupRequest{From: server}), ErrNoDatabase)
	require.ErrorIs(t, check(BackupRequest{Read: engine.Snapshot{}, Rows: Rows{Limit: 3}}), ErrInvalidRequest)
	require.ErrorIs(t, check(BackupRequest{Selection: Only{}}), ErrInvalidRequest)
	limited := src
	limited.Policy.Databases = []string{"other"}
	require.ErrorIs(t, check(BackupRequest{From: limited}), ErrDatabaseNotAllowed)
	// A read-only source can be backed up, but not locked.
	readOnly := src
	readOnly.Policy.ReadOnly = true
	require.NoError(t, check(BackupRequest{From: readOnly}))
	require.ErrorIs(t, check(BackupRequest{From: readOnly, Read: engine.PerTable{Lock: true}}), ErrReadOnly)

	files := checkingClient(t, fakeengine.New(fakeengine.Options{Files: true, NoDefiners: true}))
	file := engine.Target{Name: "f", Kind: fakeengine.FileKind, Address: engine.Address{Path: "/nowhere.fake"}}
	_, err := files.checkBackup(&BackupRequest{From: file, Dir: "/b", KeepDefiner: true})
	require.ErrorIs(t, err, engine.ErrUnsupported)
	_, err = files.checkBackup(&BackupRequest{From: file, Dir: "/b"})
	require.ErrorIs(t, err, ErrNoSuchDatabase, "a file that is not there is not backed up")
}

func TestCheckWriting(t *testing.T) {
	t.Parallel()
	c := checkingClient(t)
	to := engine.Target{Name: "dst", Kind: fakeengine.Kind, Address: engine.Address{Host: "b"}}

	got, _, err := c.checkWriting(to, "shop", false)
	require.NoError(t, err)
	require.Equal(t, "shop", got.Database, "the name given for one that has none")
	require.Equal(t, fakeengine.DefaultPort, got.Address.Port)
	named := to
	named.Database = "copy"
	got, _, err = c.checkWriting(named, "shop", false)
	require.NoError(t, err)
	require.Equal(t, "copy", got.Database)

	readOnly := to
	readOnly.Policy.ReadOnly = true
	_, _, err = c.checkWriting(readOnly, "shop", false)
	require.ErrorIs(t, err, ErrReadOnly)
	limited := to
	limited.Policy.Databases = []string{"copy"}
	_, _, err = c.checkWriting(limited, "shop", false)
	require.ErrorIs(t, err, ErrDatabaseNotAllowed)

	noCreate := checkingClient(t, fakeengine.New(fakeengine.Options{NoCreateDatabase: true}))
	_, _, err = noCreate.checkWriting(to, "shop", true)
	require.ErrorIs(t, err, engine.ErrUnsupported)

	// Nothing about the backup is looked at before its target is.
	_, err = c.PrepareRestore(context.Background(), RestoreRequest{To: to})
	require.ErrorIs(t, err, ErrInvalidRequest)
	_, err = c.PrepareRestore(context.Background(), RestoreRequest{Dir: "/nowhere", To: to})
	require.ErrorIs(t, err, ErrNotBackup)
}

func TestGuard_Units(t *testing.T) {
	t.Parallel()
	m := &archive.Manifest{
		Tables:  []engine.Object{{Name: "users_2026"}, {Name: "orders"}},
		Parents: map[string][]engine.Object{"users_2026": {{Name: "users"}}, "crm.notes": {{Name: "all_notes"}}},
	}
	unit := func(kind engine.CoverKind, table string) archive.Unit {
		return archive.Unit{Covers: engine.Coverage{Kind: kind, Table: object(table)}}
	}
	ask := func(units ...archive.Unit) (tables []GuardedTable) {
		require.NoError(t, Guard(func(got []GuardedTable) error { tables = got; return nil }).checkUnits(m, units, nil))
		return tables
	}
	users := GuardedTable{Object: engine.Object{Name: "users_2026"}, Parents: []engine.Object{{Name: "users"}}}
	orders := GuardedTable{Object: engine.Object{Name: "orders"}}
	require.Equal(t, []GuardedTable{users}, ask(unit(engine.CoverTable, "users_2026")))
	require.Equal(t, []GuardedTable{users, orders}, ask(unit(engine.CoverAll, "")))
	require.Equal(t, []GuardedTable{users, orders}, ask(unit(engine.CoverTriggers, "")))
	require.NoError(t, Guard(func(got []GuardedTable) error {
		require.Equal(t, []GuardedTable{orders}, got, "definitions that are divided")
		return nil
	}).checkUnits(m, []archive.Unit{unit(engine.CoverAll, "")}, map[engine.Object]bool{{Name: "orders"}: true, {Name: "users_2026"}: false}))
	require.Empty(t, ask(unit(engine.CoverViews, "")))
	require.Equal(t, []GuardedTable{{Object: engine.Object{Schema: "crm", Name: "notes"}, Parents: []engine.Object{{Name: "all_notes"}}}},
		ask(unit(engine.CoverTriggers, "crm.notes")), "a table the manifest does not list")
}

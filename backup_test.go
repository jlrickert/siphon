package siphon_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"filippo.io/age"
	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/stretchr/testify/require"
)

// backup takes a backup of the database on s's server into dir.
func (s *stack) backup(t *testing.T, req siphon.BackupRequest) *siphon.BackupResult {
	t.Helper()
	job, err := s.client.PrepareBackup(context.Background(), req)
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	result, err := job.Run(context.Background(), nil)
	require.NoError(t, err)
	return result
}

func (s *stack) restore(t *testing.T, req siphon.RestoreRequest) *siphon.RestoreResult {
	t.Helper()
	job, err := s.client.PrepareRestore(context.Background(), req)
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	result, err := job.Run(context.Background(), nil)
	require.NoError(t, err)
	return result
}

func TestBackup_RoundTrip(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()
	rt := s.client.Runtime()

	job, err := s.client.PrepareBackup(ctx, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/backups/one", Jobs: 3})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	require.Equal(t, "dev", job.From)
	require.Equal(t, 3, job.Jobs)
	require.NotEmpty(t, job.Steps)
	for _, step := range job.Steps {
		require.NotContains(t, strings.Join(append(step.Dump.Args, step.Dump.Env...), " "), password)
	}
	_, err = rt.Stat("/backups/one", false)
	require.ErrorIs(t, err, fs.ErrNotExist, "preparing makes nothing")

	var mu sync.Mutex
	finished := 0
	result, err := job.Run(ctx, func(e engine.Event) {
		mu.Lock()
		defer mu.Unlock()
		if e.Kind == engine.EventFinished {
			finished++
			require.Equal(t, engine.StatusDone, e.Status)
		}
	})
	require.NoError(t, err)
	require.Equal(t, len(job.Steps), finished)
	require.Positive(t, result.Bytes)

	m := result.Manifest
	require.Equal(t, archive.FormatVersion, m.Format)
	require.Equal(t, "one", m.Name)
	require.Equal(t, fakeengine.Kind, m.Engine)
	require.Equal(t, "fake 1.0", m.ServerVersion)
	require.Equal(t, "dev", m.Source)
	require.Equal(t, "shop", m.Database)
	require.Equal(t, archive.Zstd, m.Compression)
	require.False(t, m.Partial)
	require.False(t, m.Snapshot)
	require.Equal(t, []engine.Object{{Name: "customers"}, {Name: "order_items"}, {Name: "orders"}, {Name: "products"}}, m.Tables)
	require.Equal(t, result.Bytes, m.Bytes())
	require.Len(t, m.Units, len(job.Steps))
	for i, unit := range m.Units {
		step := job.Steps[i]
		require.Equal(t, step.Phase, unit.Phase)
		require.Equal(t, step.Covers, unit.Covers)
		require.Equal(t, step.Cleanup, unit.Cleanup)
		require.Equal(t, step.Parallel, unit.Parallel)
	}
	require.Equal(t, rt.Clock().Now().UTC(), m.CreatedAt)

	// What was written is what is read back, and holds no password.
	verified, err := s.client.VerifyBackup(ctx, "/backups/one")
	require.NoError(t, err)
	require.Equal(t, m, verified)
	var sql bytes.Buffer
	n, err := s.client.ExtractBackup(ctx, "/backups/one", &sql)
	require.NoError(t, err)
	require.Equal(t, m.Bytes(), n)
	require.Contains(t, sql.String(), "customer50@example.com")
	require.NotContains(t, sql.String(), password)
	require.NotContains(t, sql.String(), fakeengine.ShopDefiner, "definers are stripped when the backup is taken")

	s.server.Put("copy", fakeengine.NewDB())
	restore, err := s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/backups/one", To: s.target("dst", "copy")})
	require.NoError(t, err)
	defer func() { require.NoError(t, restore.Close()) }()
	require.Equal(t, "/backups/one", restore.From)
	require.Equal(t, "dst", restore.To)
	require.Empty(t, restore.Pending)
	require.Empty(t, restore.Notices)
	require.Len(t, restore.Steps, len(m.Units))
	for i, step := range restore.Steps {
		require.Equal(t, m.Units[i].Bytes, step.Estimate)
		require.Empty(t, step.Dump.Tool, "a restore reads files")
	}
	restored, err := restore.Run(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, m.Bytes(), restored.Bytes)
	shop, _ := s.server.Get("shop")
	copied, _ := s.server.Get("copy")
	for _, name := range fakeengine.ShopTables {
		require.Equal(t, shop.Tables[name].Rows, copied.Tables[name].Rows, name)
	}
	require.Len(t, copied.Views, 1)
	require.Len(t, copied.Routines, 2)
	require.Len(t, copied.Triggers, 1)
	require.Len(t, copied.Events, 1)
	require.Empty(t, copied.Views["order_totals"].Definer)

	_, err = restore.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrJobUsed)
	_, err = job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrJobUsed)

	entries, err := s.client.ListBackups(ctx, "/backups")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "/backups/one", entries[0].Dir)
	entries, err = s.client.ListBackups(ctx, "/no/backups/here")
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestBackup_KeepDefinerAndCompression(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	result := s.backup(t, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/b", KeepDefiner: true, Compression: archive.None})
	require.True(t, result.Manifest.KeepDefiner)
	require.Equal(t, archive.None, result.Manifest.Compression)
	require.True(t, strings.HasSuffix(result.Manifest.Units[0].File, ".sql"))
	data, err := s.client.Runtime().ReadFile(filepath.Join("/b", result.Manifest.Units[len(result.Manifest.Units)-1].File))
	require.NoError(t, err)
	require.Contains(t, string(data), fakeengine.ShopDefiner, "an uncompressed unit is plain SQL, definers kept")

	s.server.Put("kept", fakeengine.NewDB())
	s.restore(t, siphon.RestoreRequest{Dir: "/b", To: s.target("dst", "kept")})
	kept, _ := s.server.Get("kept")
	require.Equal(t, fakeengine.ShopDefiner, kept.Views["order_totals"].Definer)
}

func TestBackup_Refusals(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()
	rt := s.client.Runtime()
	require.NoError(t, rt.Mkdir("/there", 0o700, true))

	// Refused before connecting: nothing listens where these point.
	for _, tc := range []struct {
		req  siphon.BackupRequest
		want error
	}{
		{siphon.BackupRequest{From: unreachable("shop"), Dir: "/there"}, siphon.ErrBackupExists},
		{siphon.BackupRequest{From: unreachable("shop")}, siphon.ErrInvalidRequest},
		{siphon.BackupRequest{From: unreachable(""), Dir: "/b"}, siphon.ErrNoDatabase},
		{siphon.BackupRequest{From: unreachable("shop"), Dir: "/b", Compression: "xz"}, siphon.ErrInvalidRequest},
		{siphon.BackupRequest{From: unreachable("shop"), Dir: "/b", Read: engine.Snapshot{}, Rows: siphon.Rows{Limit: 1}}, siphon.ErrInvalidRequest},
		{siphon.BackupRequest{From: engine.Target{Kind: "oracle"}, Dir: "/b"}, siphon.ErrUnknownEngine},
	} {
		_, err := s.client.PrepareBackup(ctx, tc.req)
		require.ErrorIs(t, err, tc.want)
		var opErr *siphon.OpError
		require.ErrorAs(t, err, &opErr)
		require.Equal(t, "backup", opErr.Op)
	}

	_, err := s.client.PrepareBackup(ctx, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/b", Selection: siphon.Objects{Tables: []string{"nope"}}})
	require.ErrorIs(t, err, siphon.ErrNoSuchObject)
	_, err = rt.Stat("/b", false)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

// A backup that does not finish is removed, whatever stopped it.
func TestBackup_FailureLeavesNothing(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()
	rt := s.client.Runtime()

	job, err := s.client.PrepareBackup(ctx, siphon.BackupRequest{
		From: s.target("dev", "shop"), Dir: "/backups/broken",
		Rows: siphon.Rows{Where: map[string]string{"orders": "nope > 1"}},
	})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	result, err := job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrBackupFailed)
	var failure *siphon.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, "orders", failure.Steps[0].Covers.Table.Name)
	require.Nil(t, result.Manifest)
	_, err = rt.Stat("/backups/broken", false)
	require.ErrorIs(t, err, fs.ErrNotExist)

	cancelled, cancel := context.WithCancel(ctx)
	job, err = s.client.PrepareBackup(cancelled, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/backups/cancelled"})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	cancel()
	_, err = job.Run(cancelled, nil)
	require.ErrorIs(t, err, siphon.ErrBackupFailed)
	require.ErrorIs(t, err, context.Canceled)
	_, err = rt.Stat("/backups/cancelled", false)
	require.ErrorIs(t, err, fs.ErrNotExist)

	// A directory made between preparing and running is not taken over,
	// nor removed.
	job, err = s.client.PrepareBackup(ctx, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/backups/raced"})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	require.NoError(t, rt.WriteFile("/backups/raced/mine.txt", []byte("mine"), 0o600))
	_, err = job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrBackupExists)
	data, err := rt.ReadFile("/backups/raced/mine.txt")
	require.NoError(t, err)
	require.Equal(t, "mine", string(data))
}

func TestBackup_AMissingToolMakesNothing(t *testing.T) {
	t.Parallel()
	s := newStack(t, func(o *siphon.Options) {
		o.LookPath = func(name string) (string, error) {
			if name == fakeengine.DumpTool {
				return "", errors.New("not installed")
			}
			return fakeengine.LookPath(name)
		}
	})
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()
	job, err := s.client.PrepareBackup(ctx, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/b"})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	require.Len(t, job.Notices, 1, "one notice for a program, however many steps run it")
	require.Equal(t, siphon.NoticeToolMissing, job.Notices[0].Code)
	_, err = job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrToolNotFound)
	_, err = s.client.Runtime().Stat("/b", false)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestBackup_PartialRecordsItsFilters(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	result := s.backup(t, siphon.BackupRequest{
		From: s.target("dev", "shop"), Dir: "/b",
		Selection: siphon.Objects{Tables: []string{"orders", "customers"}},
		Rows:      siphon.Rows{Where: map[string]string{"orders": "id <= 10"}},
	})
	m := result.Manifest
	require.True(t, m.Partial)
	require.Equal(t, map[string]archive.Filter{"orders": {Where: "id <= 10"}}, m.Filters)
	require.True(t, hasCode(result.Notices, siphon.NoticeRowsFiltered))

	s.server.Put("copy", fakeengine.NewDB())
	restored := s.restore(t, siphon.RestoreRequest{Dir: "/b", To: s.target("dst", "copy")})
	require.Contains(t, restored.Notices, engine.Notice{
		Code: siphon.NoticeBackupPartial, Text: "the backup is partial: it holds 2 tables, with only some of the rows of: orders",
	})
	copied, _ := s.server.Get("copy")
	require.Len(t, copied.Tables, 2)
	require.Len(t, copied.Tables["orders"].Rows, 10)
	require.Empty(t, copied.Views)

	// Leaving out only a kind of object is partial too.
	result = s.backup(t, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/c", Selection: siphon.Objects{Events: siphon.IncludeNo}})
	require.True(t, result.Manifest.Partial)
	require.Empty(t, result.Manifest.Filters)
}

func hasCode(notices []engine.Notice, code string) bool {
	for _, n := range notices {
		if n.Code == code {
			return true
		}
	}
	return false
}

// refusing fails the test if anything connects.
type refusing struct{ t *testing.T }

func (r refusing) Connect(context.Context, engine.Target, engine.Need) (engine.Link, error) {
	r.t.Error("connected")
	return nil, errors.New("connected")
}

func TestRestore_VerifiesBeforeConnecting(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()
	rt := s.client.Runtime()
	m := s.backup(t, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/b"}).Manifest

	file := filepath.Join("/b", m.Units[len(m.Units)/2].File)
	data, err := rt.ReadFile(file)
	require.NoError(t, err)
	data[0] ^= 0xff
	require.NoError(t, rt.WriteFile(file, data, 0o600))

	strict, err := siphon.New(siphon.Options{
		Runtime: rt, Engines: []engine.Engine{fakeengine.New(fakeengine.Options{})}, Connector: refusing{t}, LookPath: fakeengine.LookPath,
	})
	require.NoError(t, err)
	_, err = strict.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/b", To: s.target("dst", "copy"), Force: true, CreateDatabase: true})
	require.ErrorIs(t, err, siphon.ErrCorrupt)
	require.ErrorContains(t, err, m.Units[len(m.Units)/2].File+": checksum does not match")
	var opErr *siphon.OpError
	require.ErrorAs(t, err, &opErr)
	require.Equal(t, "restore", opErr.Op)

	_, err = s.client.VerifyBackup(ctx, "/b")
	require.ErrorIs(t, err, siphon.ErrCorrupt)
	require.ErrorAs(t, err, &opErr)
	require.Equal(t, "verify", opErr.Op)
	require.Equal(t, "/b", opErr.Target)
	var out bytes.Buffer
	_, err = s.client.ExtractBackup(ctx, "/b", &out)
	require.ErrorIs(t, err, siphon.ErrCorrupt)
	require.Zero(t, out.Len())

	_, err = strict.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/nothing", To: s.target("dst", "copy")})
	require.ErrorIs(t, err, siphon.ErrNotBackup)
}

// A file changed after preparing, while a dry run or a question waits, is
// refused by Run before anything is made or loaded.
func TestRestore_VerifiesAgainBeforeRunning(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()
	rt := s.client.Runtime()
	m := s.backup(t, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/b"}).Manifest

	job, err := s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/b", To: s.target("dst", "copy"), CreateDatabase: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	require.Equal(t, siphon.ActionCreateDatabase, job.Pending[0].Kind)

	file := filepath.Join("/b", m.Units[0].File)
	data, err := rt.ReadFile(file)
	require.NoError(t, err)
	data[0] ^= 0xff
	require.NoError(t, rt.WriteFile(file, data, 0o600))

	result, err := job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrCorrupt)
	require.ErrorContains(t, err, m.Units[0].File+": checksum does not match")
	require.Nil(t, result)
	_, ok := s.server.Get("copy")
	require.False(t, ok, "nothing was made")
}

// What the destination holds is looked at again too.
func TestRun_ADestinationThatChanged(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	s.server.Put("dst", fakeengine.NewDB())
	ctx := context.Background()
	s.backup(t, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/b"})
	mine := fakeengine.Shop()
	mine.Tables["orders"].Rows = mine.Tables["orders"].Rows[:2]
	untouched := func() {
		dst, _ := s.server.Get("dst")
		require.Len(t, dst.Tables["orders"].Rows, 2)
	}

	restore, err := s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/b", To: s.target("dst", "dst")})
	require.NoError(t, err)
	defer func() { require.NoError(t, restore.Close()) }()
	transfer, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{
		From: s.target("dev", "shop"), To: siphon.ToDatabase{Target: s.target("dst", "dst")}, RecoveryDir: "/r",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, transfer.Close()) }()
	require.Nil(t, transfer.Recovery)

	s.server.Put("dst", mine)
	_, err = restore.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrNotEmpty)
	untouched()
	_, err = transfer.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrDestinationChanged)
	untouched()
}

func TestRestore_Destinations(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()
	s.backup(t, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/b"})

	// Not into a database that holds anything, unless forced.
	_, err := s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/b", To: s.target("dev", "shop")})
	require.ErrorIs(t, err, siphon.ErrNotEmpty)
	require.ErrorContains(t, err, "already holds 4 tables and 4 other objects")
	modified := fakeengine.Shop()
	modified.Tables["orders"].Rows = modified.Tables["orders"].Rows[:3]
	s.server.Put("modified", modified)
	s.restore(t, siphon.RestoreRequest{Dir: "/b", To: s.target("dst", "modified"), Force: true})
	restored, _ := s.server.Get("modified")
	require.Len(t, restored.Tables["orders"].Rows, 400)

	// A database that is missing is made when asked.
	_, err = s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/b", To: s.target("dst", "new")})
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	job, err := s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/b", To: s.target("dst", "new"), CreateDatabase: true})
	require.NoError(t, err)
	require.Equal(t, []siphon.Action{{
		Kind: siphon.ActionCreateDatabase, Subject: "new", Text: "database new does not exist on dst and will be created",
	}}, job.Pending)
	_, made := s.server.Get("new")
	require.False(t, made, "preparing made nothing")
	result, err := job.Run(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, job.Close())
	require.True(t, hasCode(result.Notices, siphon.NoticeCreatedDatabase))
	created, _ := s.server.Get("new")
	require.Len(t, created.Tables["orders"].Rows, 400)

	// A server without a database takes the backup's, here on another
	// server, which is older.
	older, err := fakeengine.StartServer(fakeengine.ServerOptions{Password: password, Version: "fake 0.9"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = older.Close() })
	server := s.target("older", "")
	server.Address = older.Address()
	job, err = s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/b", To: server, CreateDatabase: true})
	require.NoError(t, err)
	require.Equal(t, "shop", job.Pending[0].Subject)
	require.Contains(t, job.Notices, engine.Notice{
		Code: siphon.NoticeOlderServer, Subject: "older",
		Text: "the backup was taken from a newer server (fake 1.0) than older (fake 0.9); it may use what this one lacks",
	})
	_, err = job.Run(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, job.Close())
	_, ok := older.Get("shop")
	require.True(t, ok)

	// Not into a read-only target, nor another engine.
	readOnly := s.target("dst", "copy")
	readOnly.Policy.ReadOnly = true
	_, err = s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/b", To: readOnly})
	require.ErrorIs(t, err, siphon.ErrReadOnly)
	_, err = s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/b", To: engine.Target{Kind: fakeengine.FileKind, Address: engine.Address{Path: "/x.fake"}}})
	require.ErrorIs(t, err, engine.ErrUnsupported)
}

// A unit that does not load has its cleanup sent, as in a transfer, and
// with ContinueOnError the rest go on.
func TestRestore_CleanupAndContinueOnError(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	rt := s.client.Runtime()
	require.NoError(t, archive.Create(rt, "/b"))
	m := &archive.Manifest{
		Format: archive.FormatVersion, Name: "b", Engine: fakeengine.Kind, Database: "shop", Compression: archive.Gzip,
		Tables: []engine.Object{{Name: "t"}},
	}
	table := &fakeengine.TableDef{Name: "t", Columns: []engine.Column{{Name: "id", Type: "int"}}, PrimaryKey: []string{"id"}}
	for i, unit := range []struct {
		unit       archive.Unit
		statements []fakeengine.Statement
	}{
		{archive.Unit{Phase: "schema", Covers: engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "t"}}},
			[]fakeengine.Statement{{Op: fakeengine.OpCreateTable, Table: table}}},
		{archive.Unit{Phase: "views", Covers: engine.Coverage{Kind: engine.CoverViews}, Cleanup: fakeengine.Statement{Op: fakeengine.OpCleanup}.Line()},
			[]fakeengine.Statement{{Op: fakeengine.OpFail, Name: "the view cannot be made"}}},
		{archive.Unit{Phase: "data", Covers: engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "t"}}},
			[]fakeengine.Statement{{Op: fakeengine.OpInsert, Name: "t", Values: []string{"1"}}}},
	} {
		w, err := archive.CreateUnit(rt, "/b", i, unit.unit, m.Compression)
		require.NoError(t, err)
		for _, statement := range unit.statements {
			_, err = io.WriteString(w, statement.Line())
			require.NoError(t, err)
		}
		require.NoError(t, w.Close())
		m.Units = append(m.Units, w.Entry())
	}
	require.NoError(t, archive.WriteManifest(rt, "/b", m))

	ctx := context.Background()
	s.server.Put("copy", fakeengine.NewDB())
	job, err := s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/b", To: s.target("dst", "copy"), ContinueOnError: true})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	result, err := job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrRestoreFailed)
	require.ErrorContains(t, err, "the view cannot be made")
	var failure *siphon.Failure
	require.ErrorAs(t, err, &failure)
	require.Len(t, failure.Steps, 1)
	require.Equal(t, engine.Phase("views"), failure.Steps[0].Phase)
	require.Equal(t, engine.StatusDone, result.Steps[2].Status, "the rest went on")
	copied, _ := s.server.Get("copy")
	require.Equal(t, 1, copied.Cleanups)
	require.Len(t, copied.Tables["t"].Rows, 1)
}

// A database that is a file is backed up from its file and restored into
// a new one.
func TestBackup_FileEngine(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	client, err := siphon.New(siphon.Options{
		Runtime: rt, Engines: []engine.Engine{fakeengine.New(fakeengine.Options{Files: true})},
		Connector: connect.Direct(rt), LookPath: fakeengine.LookPath,
	})
	require.NoError(t, err)
	host, err := rt.HostPath("/data/src.fake")
	require.NoError(t, err)
	require.NoError(t, fakeengine.WriteFile(host, fakeengine.Shop()))
	src := engine.Target{Name: "src", Kind: fakeengine.FileKind, Address: engine.Address{Path: "/data/src.fake"}}
	ctx := context.Background()

	job, err := client.PrepareBackup(ctx, siphon.BackupRequest{From: src, Dir: "/b", Jobs: 4})
	require.NoError(t, err)
	require.Equal(t, 1, job.Jobs, "a file has one writer")
	result, err := job.Run(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, job.Close())
	require.Equal(t, "/data/src.fake", result.Manifest.Database)

	dst := engine.Target{Name: "dst", Kind: fakeengine.FileKind, Address: engine.Address{Path: "/data/new/dst.fake"}}
	restore, err := client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/b", To: dst})
	require.NoError(t, err)
	require.Len(t, restore.Pending, 1)
	require.Equal(t, 1, restore.Jobs)
	_, err = restore.Run(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, restore.Close())
	dstHost, err := rt.HostPath("/data/new/dst.fake")
	require.NoError(t, err)
	db, err := fakeengine.ReadFile(dstHost)
	require.NoError(t, err)
	require.Len(t, db.Tables["orders"].Rows, 400)
}

func TestTransfer_RecoveryBackup(t *testing.T) {
	t.Parallel()
	var conn *counting
	s := newStack(t, func(o *siphon.Options) { conn = &counting{Connector: o.Connector}; o.Connector = conn })
	s.server.Put("src", fakeengine.Shop())
	old := fakeengine.Shop()
	old.Tables["orders"].Rows = old.Tables["orders"].Rows[:5]
	old.Tables["kept"] = &fakeengine.Table{Def: fakeengine.TableDef{Name: "kept"}, Rows: [][]string{}}
	s.server.Put("dst", old)
	ctx := context.Background()
	rt := s.client.Runtime()

	req := siphon.TransferRequest{
		From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")},
		Selection: siphon.Objects{Tables: []string{"orders", "order_items"}, Routines: siphon.IncludeYes}, RecoveryDir: "/backups/recovery",
	}
	job, err := s.client.PrepareTransfer(ctx, req)
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	needs, _ := conn.take()
	require.Equal(t, []engine.Need{{Database: "src", Tools: true}, {Database: "dst", Tools: true}}, needs,
		"the recovery backup reads over the destination's link")
	require.NotNil(t, job.Recovery)
	require.Equal(t, "/backups/recovery", job.Recovery.Dir)
	require.NotEmpty(t, job.Recovery.Steps, "a dry run shows what the recovery backup reads")
	require.Positive(t, job.Recovery.Jobs)
	require.Equal(t, []siphon.Action{{
		Kind: siphon.ActionRecoveryBackup, Subject: "/backups/recovery",
		Text: "what dst holds that the transfer replaces will be backed up into /backups/recovery first",
	}}, job.Pending)
	_, err = rt.Stat("/backups/recovery", false)
	require.ErrorIs(t, err, fs.ErrNotExist)

	result, err := job.Run(ctx, nil)
	require.NoError(t, err)
	require.NotNil(t, result.Recovery)
	recovery := result.Recovery.Manifest
	require.Equal(t, []engine.Object{{Name: "order_items"}, {Name: "orders"}}, recovery.Tables)
	var covers []engine.CoverKind
	for _, unit := range recovery.Units {
		covers = append(covers, unit.Covers.Kind)
	}
	require.Contains(t, covers, engine.CoverTriggers, "the triggers of the tables replaced")
	require.Contains(t, covers, engine.CoverRoutines, "routines replaced")
	require.NotContains(t, covers, engine.CoverViews, "views not replaced")
	require.NotContains(t, covers, engine.CoverEvents, "events not replaced")
	dst, _ := s.server.Get("dst")
	require.Len(t, dst.Tables["orders"].Rows, 400)

	s.server.Put("was", fakeengine.NewDB())
	s.restore(t, siphon.RestoreRequest{Dir: "/backups/recovery", To: s.target("dst", "was")})
	was, _ := s.server.Get("was")
	require.Len(t, was.Tables["orders"].Rows, 5)
	require.NotContains(t, was.Tables, "kept")
	conn.take()

	// Nothing of it there, nothing to recover.
	s.server.Put("empty", fakeengine.NewDB())
	req.To, req.RecoveryDir = siphon.ToDatabase{Target: s.target("dst", "empty")}, "/backups/none"
	job, err = s.client.PrepareTransfer(ctx, req)
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	require.Nil(t, job.Recovery)
	require.Empty(t, job.Pending)
	result, err = job.Run(ctx, nil)
	require.NoError(t, err)
	require.Nil(t, result.Recovery)
	_, err = rt.Stat("/backups/none", false)
	require.ErrorIs(t, err, fs.ErrNotExist)

	// Rows only appended, or a file, replace nothing in a database. The
	// directory is not even looked at.
	for _, req := range []siphon.TransferRequest{
		{From: s.target("src", "src"), To: siphon.ToFile{Path: "/out.sql"}, RecoveryDir: "/backups/recovery"},
		{From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "empty")}, Content: engine.ContentDataAppend,
			Selection: siphon.Objects{Tables: []string{"orders"}}, RecoveryDir: "/backups/recovery"},
	} {
		job, err := s.client.PrepareTransfer(ctx, req)
		require.NoError(t, err)
		require.Nil(t, job.Recovery)
		require.Empty(t, job.Pending)
		require.NoError(t, job.Close())
	}
	_, err = s.client.PrepareTransfer(ctx, siphon.TransferRequest{
		From: unreachable("shop"), To: siphon.ToDatabase{Target: unreachable("copy")}, RecoveryDir: "/backups/recovery",
	})
	require.ErrorIs(t, err, siphon.ErrBackupExists)
}

// A recovery backup that fails stops the transfer before it writes.
func TestTransfer_RecoveryBackupFailing(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("src", fakeengine.Shop())
	old := fakeengine.Shop()
	old.Tables["orders"].Rows = old.Tables["orders"].Rows[:5]
	s.server.Put("dst", old)
	ctx := context.Background()
	rt := s.client.Runtime()
	// Made after preparing, so the backup's directory is there when it
	// runs.
	job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{
		From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")}, RecoveryDir: "/backups/r",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	require.NoError(t, rt.Mkdir("/backups/r", 0o700, true))
	result, err := job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrBackupFailed)
	require.ErrorIs(t, err, siphon.ErrBackupExists)
	require.ErrorContains(t, err, "backing up what dst would lose, before anything is written")
	require.Nil(t, result)
	dst, _ := s.server.Get("dst")
	require.Len(t, dst.Tables["orders"].Rows, 5, "nothing was written")
}

// A caller that keeps a record of its backups hears of this one while the
// destination is as it was, and can still stop the transfer.
func TestTransfer_OnRecovery(t *testing.T) {
	t.Parallel()
	for _, refused := range []error{nil, errors.New("no room for the record")} {
		s := newStack(t)
		s.server.Put("src", fakeengine.Shop())
		old := fakeengine.Shop()
		old.Tables["orders"].Rows = old.Tables["orders"].Rows[:5]
		s.server.Put("dst", old)
		ctx := context.Background()
		calls := 0
		job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{
			From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")}, RecoveryDir: "/backups/r",
			OnRecovery: func(b *siphon.BackupResult) error {
				calls++
				require.NotEmpty(t, b.Manifest.Checksum)
				dst, _ := s.server.Get("dst")
				require.Len(t, dst.Tables["orders"].Rows, 5, "something was written before")
				return refused
			},
		})
		require.NoError(t, err)
		result, err := job.Run(ctx, nil)
		require.NoError(t, job.Close())
		require.ErrorIs(t, err, refused)
		require.Equal(t, 1, calls)
		require.NotNil(t, result.Recovery)
		if dst, _ := s.server.Get("dst"); refused != nil {
			require.Len(t, dst.Tables["orders"].Rows, 5, "nothing was written")
		}
	}
}

// A view that is replaced takes its triggers with it, so they are in the
// recovery backup too; and its steps are told apart from the transfer's.
func TestTransfer_RecoveryBackupOfAViewsTriggers(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("src", fakeengine.Shop())
	old := fakeengine.Shop()
	old.Triggers["trg_totals"] = &fakeengine.Trigger{Table: "order_totals"}
	s.server.Put("dst", old)
	ctx := context.Background()
	job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{
		From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")},
		Selection: siphon.Only{Kinds: []siphon.ObjectKind{siphon.KindViews}}, RecoveryDir: "/backups/r",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	require.NotNil(t, job.Recovery)

	var mu sync.Mutex
	started := map[bool]int{}
	result, err := job.Run(ctx, func(e engine.Event) {
		mu.Lock()
		defer mu.Unlock()
		if e.Kind == engine.EventStarted {
			started[e.Recovery]++
		}
	})
	require.NoError(t, err)
	require.Equal(t, map[bool]int{true: len(job.Recovery.Steps), false: len(job.Steps)}, started)
	var covers []engine.Coverage
	for _, unit := range result.Recovery.Manifest.Units {
		covers = append(covers, unit.Covers)
	}
	require.Contains(t, covers, engine.Coverage{Kind: engine.CoverTriggers, Table: engine.Object{Name: "order_totals"}})
}

// A transfer that fails after its recovery backup was taken says where that
// backup is.
func TestTransfer_FailingAfterItsRecoveryBackup(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("src", fakeengine.Shop())
	s.server.Put("dst", fakeengine.Shop())
	ctx := context.Background()
	job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{
		From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")}, RecoveryDir: "/backups/r",
		Rows: siphon.Rows{Where: map[string]string{"orders": "nope > 1"}},
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	result, err := job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
	require.NotNil(t, result.Recovery)
	require.Equal(t, "/backups/r", result.Recovery.Dir)
	_, err = s.client.VerifyBackup(ctx, result.Recovery.Dir)
	require.NoError(t, err)
}

// A view that takes the place of a table replaces it, rows and all.
func TestTransfer_RecoveryBackupOfATableAViewReplaces(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("src", fakeengine.Shop())
	old := fakeengine.NewDB()
	old.Tables["order_totals"] = &fakeengine.Table{
		Def: fakeengine.TableDef{Name: "order_totals", Columns: []engine.Column{{Name: "id", Type: "int"}}}, Rows: [][]string{{"1"}},
	}
	s.server.Put("dst", old)
	ctx := context.Background()
	job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{
		From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")}, RecoveryDir: "/r",
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	result, err := job.Run(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, []engine.Object{{Name: "order_totals"}}, result.Recovery.Manifest.Tables)
}

func TestBackup_Encrypted(t *testing.T) {
	t.Parallel()
	id, err := age.GenerateHybridIdentity()
	require.NoError(t, err)
	older, err := age.GenerateX25519Identity() //nolint:staticcheck // the older kind is accepted
	require.NoError(t, err)
	asked := 0
	var keys []age.Identity
	s := newStack(t, func(o *siphon.Options) {
		o.Identities = func(context.Context) ([]age.Identity, error) { asked++; return keys, nil }
	})
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()

	s.backup(t, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/backups/plain"})
	s.backup(t, siphon.BackupRequest{From: s.target("dev", "shop"), Dir: "/backups/locked", EncryptFor: []age.Recipient{id.Recipient()}})
	_, err = s.client.VerifyBackup(ctx, "/backups/plain")
	require.NoError(t, err)
	require.Zero(t, asked, "nothing so far needed a private key")

	// Refused before anything is connected to, and said to be locked, not corrupt.
	for range 2 {
		_, err = s.client.PrepareRestore(ctx, siphon.RestoreRequest{Dir: "/backups/locked", To: unreachable("x")})
		if keys == nil {
			require.ErrorIs(t, err, siphon.ErrNeedsKey)
		} else {
			require.ErrorIs(t, err, siphon.ErrWrongKey)
		}
		require.NotErrorIs(t, err, siphon.ErrCorrupt)
		keys = []age.Identity{older}
	}
	both := []age.Recipient{id.Recipient(), older.Recipient()}
	_, err = s.client.PrepareBackup(ctx, siphon.BackupRequest{From: unreachable("x"), Dir: "/backups/both", EncryptFor: both})
	require.ErrorIs(t, err, siphon.ErrInvalidRequest)
	_, err = s.client.PrepareTransfer(ctx, siphon.TransferRequest{From: unreachable("x"), To: siphon.ToDatabase{Target: unreachable("y")}, RecoveryDir: "/r", EncryptFor: both})
	require.ErrorIs(t, err, siphon.ErrInvalidRequest)
}

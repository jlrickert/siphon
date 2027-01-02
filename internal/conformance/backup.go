package conformance

import (
	"bytes"
	"context"
	"path/filepath"
	"sync"
	"testing"

	"filippo.io/age"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

// step runs f as a subtest, and stops t when it fails. The harness names a
// test's databases after it, so a case that needs a second database of a
// kind (another seeded one, another empty one) makes it in a step.
func step(t *testing.T, name string, f func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, f) {
		t.FailNow()
	}
}

// backup takes a backup of req.From into a new directory and returns its
// directory and result. Every step must be done.
func (s *suite) backup(t *testing.T, req siphon.BackupRequest) (string, *siphon.BackupResult) {
	t.Helper()
	if req.Dir == "" {
		req.Dir = filepath.Join(t.TempDir(), "backup")
	}
	job, err := s.h.Client.PrepareBackup(s.ctx, req)
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	_, err = s.h.Client.Runtime().Stat(req.Dir, false)
	require.Error(t, err, "preparing a backup made its directory")
	result, err := job.Run(s.ctx, nil)
	require.NoError(t, err)
	require.NotNil(t, result.Manifest)
	for _, step := range result.Steps {
		require.Equal(t, engine.StatusDone, step.Status, "%s: %v", engine.StepName(step.Phase, step.Covers, step.Chunk), step.Err)
	}
	return req.Dir, result
}

// restore prepares and runs a restore, and requires every step done.
func (s *suite) restore(t *testing.T, req siphon.RestoreRequest) *siphon.RestoreResult {
	t.Helper()
	job, err := s.h.Client.PrepareRestore(s.ctx, req)
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	result, err := job.Run(s.ctx, nil)
	require.NoError(t, err)
	require.NotEmpty(t, result.Steps)
	for _, step := range result.Steps {
		require.Equal(t, engine.StatusDone, step.Status, "%s: %v", engine.StepName(step.Phase, step.Covers, step.Chunk), step.Err)
	}
	return result
}

// restoreTables restores dir, a backup of the shop's orders and
// order_items alone, into dst, which is empty, and returns the tables dst
// then holds. Where tables move alone (Harness.TablesAlone) the backup
// lacks what they need, so dst first gets the rest of src's shop and the
// restore is forced over it.
func (s *suite) restoreTables(t *testing.T, dir string, src, dst engine.Target) (*siphon.RestoreResult, []string) {
	t.Helper()
	if !s.h.TablesAlone {
		return s.restore(t, siphon.RestoreRequest{Dir: dir, To: dst}), []string{"order_items", "orders"}
	}
	s.transfer(t, whole(src, dst))
	s.query(t, dst, "DROP TABLE order_items")
	s.query(t, dst, "DROP TABLE orders")
	return s.restore(t, siphon.RestoreRequest{Dir: dir, To: dst, Force: true}), ShopTables
}

// restoreErr is the error preparing req gives.
func (s *suite) restoreErr(t *testing.T, req siphon.RestoreRequest) error {
	t.Helper()
	job, err := s.h.Client.PrepareRestore(s.ctx, req)
	if err == nil {
		_ = job.Close()
	}
	return err
}

func (s *suite) backupRoundTrip(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	dir, result := s.backup(t, siphon.BackupRequest{From: src})
	m := result.Manifest
	require.Equal(t, s.h.Engine.Kind(), m.Engine)
	require.Equal(t, src.Label(), m.Source)
	require.False(t, m.Partial)
	require.NotEmpty(t, m.ServerVersion)
	var tables []string
	for _, table := range m.Tables {
		tables = append(tables, table.String())
	}
	require.Equal(t, ShopTables, tables)
	require.Len(t, m.Units, len(result.Steps))

	verified, err := s.h.Client.VerifyBackup(s.ctx, dir)
	require.NoError(t, err)
	require.Equal(t, m, verified)
	entries, err := s.h.Client.ListBackups(s.ctx, filepath.Dir(dir))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, dir, entries[0].Dir)
	var sql bytes.Buffer
	n, err := s.h.Client.ExtractBackup(s.ctx, dir, &sql)
	require.NoError(t, err)
	require.EqualValues(t, sql.Len(), n)
	require.Equal(t, m.Bytes(), n)
	require.Contains(t, sql.String(), s.h.DumpNeedle)
	if password, ok := src.Credential.(engine.Password); ok && password.Value != "" {
		require.NotContains(t, sql.String(), password.Value)
	}

	s.restore(t, siphon.RestoreRequest{Dir: dir, To: dst})
	s.same(t, src, dst)
	srcInv, dstInv := s.inventory(t, src), s.inventory(t, dst)
	require.ElementsMatch(t, tableNames(srcInv), tableNames(dstInv))
	require.Len(t, dstInv.Views, len(srcInv.Views))
	require.Len(t, dstInv.Triggers, len(srcInv.Triggers))
	require.Len(t, dstInv.Routines, len(srcInv.Routines))

	// A failed backup leaves nothing behind.
	failed := filepath.Join(t.TempDir(), "failed")
	job, err := s.h.Client.PrepareBackup(s.ctx, siphon.BackupRequest{
		From: src, Dir: failed, Rows: siphon.Rows{Where: map[string]string{"orders": "no_such_column > 1"}},
	})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	_, err = job.Run(s.ctx, nil)
	require.ErrorIs(t, err, siphon.ErrBackupFailed)
	var failure *siphon.Failure
	require.ErrorAs(t, err, &failure)
	_, err = s.h.Client.Runtime().Stat(failed, false)
	require.Error(t, err, "a failed backup is removed")

	// A backup is written into a new directory only.
	_, err = s.h.Client.PrepareBackup(s.ctx, siphon.BackupRequest{From: src, Dir: dir})
	require.ErrorIs(t, err, siphon.ErrBackupExists)
}

func (s *suite) partialRestore(t *testing.T) {
	src := s.h.Seeded(t)
	dir, _ := s.backup(t, siphon.BackupRequest{From: src})
	some := siphon.Objects{Tables: []string{"orders", "order_items"}}

	step(t, "some tables of a whole backup", func(t *testing.T) {
		dst := s.h.Empty(t)
		err := s.restoreErr(t, siphon.RestoreRequest{Dir: dir, To: dst, Selection: siphon.Objects{Tables: []string{"no_such_table"}}})
		require.ErrorIs(t, err, siphon.ErrNoSuchObject)
		s.restore(t, siphon.RestoreRequest{Dir: dir, To: dst, Selection: some})
		inv := s.inventory(t, dst)
		require.ElementsMatch(t, []string{"order_items", "orders"}, tableNames(inv))
		require.Empty(t, inv.Views, "naming tables leaves out views")
		require.Empty(t, inv.Routines, "naming tables leaves out routines")
		s.same(t, src, dst, "orders", "order_items")

		// Again, over what is there.
		s.restore(t, siphon.RestoreRequest{Dir: dir, To: dst, Selection: some, Force: true})
		s.same(t, src, dst, "orders", "order_items")
	})

	without := siphon.Objects{Exclude: []string{"customers"}}
	step(t, "a whole backup without a table", func(t *testing.T) {
		dst := s.h.Empty(t)
		s.restore(t, siphon.RestoreRequest{Dir: dir, To: dst, Selection: without})
		require.ElementsMatch(t, []string{"order_items", "orders", "products"}, tableNames(s.inventory(t, dst)))
		s.same(t, src, dst, "orders", "order_items", "products")
	})

	step(t, "a whole backup without a table, where that is", func(t *testing.T) {
		dst := s.h.Seeded(t)
		s.query(t, dst, "UPDATE customers SET name = 'here'")
		s.query(t, dst, "DELETE FROM order_items WHERE id > 10")
		s.restore(t, siphon.RestoreRequest{Dir: dir, To: dst, Selection: without, Force: true})
		require.ElementsMatch(t, ShopTables, tableNames(s.inventory(t, dst)))
		require.EqualValues(t, 50, s.count(t, dst, "customers WHERE name = 'here'"))
		s.same(t, src, dst, "orders", "order_items", "products")
	})

	// A backup of some rows of some tables is partial, and says so when it
	// is restored.
	step(t, "a partial backup", func(t *testing.T) {
		dir, result := s.backup(t, siphon.BackupRequest{From: src, Selection: some, Rows: siphon.Rows{Limit: 100}})
		m := result.Manifest
		require.True(t, m.Partial)
		require.Equal(t, archive.Filter{Limit: 100}, m.Filters["orders"])
		require.Len(t, m.Tables, 2)
		dst := s.h.Empty(t)
		restored, tables := s.restoreTables(t, dir, src, dst)
		require.True(t, hasNotice(restored.Notices, siphon.NoticeBackupPartial))
		require.ElementsMatch(t, tables, tableNames(s.inventory(t, dst)))
		require.EqualValues(t, 100, s.count(t, dst, "orders"))
	})
}

func (s *suite) snapshotBackup(t *testing.T) {
	src := s.h.Seeded(t)
	dir, result := s.backup(t, siphon.BackupRequest{From: src, Read: engine.Snapshot{}, Jobs: 4})
	require.Len(t, result.Manifest.Units, 1)
	require.True(t, result.Manifest.Snapshot)
	require.True(t, result.Manifest.WholeOnly())
	require.Equal(t, 1, result.Jobs)

	dst := s.h.Empty(t)
	err := s.restoreErr(t, siphon.RestoreRequest{Dir: dir, To: dst, Selection: siphon.Objects{Tables: []string{"orders"}}})
	require.ErrorIs(t, err, siphon.ErrRestoreWhole)
	s.restore(t, siphon.RestoreRequest{Dir: dir, To: dst})
	s.same(t, src, dst)
}

// key is the private key of the clients under the suite.
var key = sync.OnceValues(age.GenerateHybridIdentity)

// Identities is for the siphon.Options of a client under the suite.
func Identities(context.Context) ([]age.Identity, error) {
	id, err := key()
	return []age.Identity{id}, err
}

func (s *suite) encryptedBackup(t *testing.T) {
	id, err := key()
	require.NoError(t, err)
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	dir, result := s.backup(t, siphon.BackupRequest{From: src, EncryptFor: []age.Recipient{id.Recipient()}})
	require.True(t, result.Manifest.Encrypted)
	for _, unit := range result.Manifest.Units {
		require.Regexp(t, `^units/\d{4}\.age$`, filepath.ToSlash(unit.File))
	}
	verified, err := s.h.Client.VerifyBackup(s.ctx, dir)
	require.NoError(t, err)
	require.Equal(t, result.Manifest, verified)
	var sql bytes.Buffer
	_, err = s.h.Client.ExtractBackup(s.ctx, dir, &sql)
	require.NoError(t, err)
	require.Contains(t, sql.String(), s.h.DumpNeedle)
	s.restore(t, siphon.RestoreRequest{Dir: dir, To: dst})
	s.same(t, src, dst)

	// Some of it, whose definitions an engine may have to take apart.
	step(t, "some tables", func(t *testing.T) {
		part := s.h.Seeded(t)
		s.query(t, part, "DELETE FROM order_items WHERE id > 7")
		s.restore(t, siphon.RestoreRequest{Dir: dir, To: part, Force: true, Selection: siphon.Objects{Tables: []string{"orders", "order_items"}}})
		s.same(t, src, part)
	})
}

func (s *suite) tamperedBackup(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	dir, result := s.backup(t, siphon.BackupRequest{From: src})
	rt := s.h.Client.Runtime()

	// Flip a byte of the largest file, keeping its size.
	largest := result.Manifest.Units[0]
	for _, unit := range result.Manifest.Units {
		if unit.Size > largest.Size {
			largest = unit
		}
	}
	file := filepath.Join(dir, largest.File)
	data, err := rt.ReadFile(file)
	require.NoError(t, err)
	data[len(data)/2] ^= 0xff
	require.NoError(t, rt.WriteFile(file, data, 0o600))

	_, err = s.h.Client.VerifyBackup(s.ctx, dir)
	require.ErrorIs(t, err, siphon.ErrCorrupt)
	require.ErrorContains(t, err, largest.File)
	var sql bytes.Buffer
	_, err = s.h.Client.ExtractBackup(s.ctx, dir, &sql)
	require.ErrorIs(t, err, siphon.ErrCorrupt)
	require.Zero(t, sql.Len(), "nothing is extracted from a corrupt backup")

	// Refused before anything connects: the destination need not even be
	// there.
	require.ErrorIs(t, s.restoreErr(t, siphon.RestoreRequest{Dir: dir, To: unreachable(dst)}), siphon.ErrCorrupt)
	require.ErrorIs(t, s.restoreErr(t, siphon.RestoreRequest{Dir: dir, To: dst, Force: true}), siphon.ErrCorrupt)
	require.Empty(t, tableNames(s.inventory(t, dst)))

	// A file missing, or the manifest gone, is as bad.
	require.NoError(t, rt.Remove(file, false))
	require.ErrorIs(t, s.restoreErr(t, siphon.RestoreRequest{Dir: dir, To: dst}), siphon.ErrCorrupt)
	require.NoError(t, rt.Remove(filepath.Join(dir, archive.ManifestName), false))
	require.ErrorIs(t, s.restoreErr(t, siphon.RestoreRequest{Dir: dir, To: dst}), siphon.ErrNotBackup)
}

func (s *suite) restoreNotEmpty(t *testing.T) {
	src := s.h.Seeded(t)
	// No other table refers to order_items, so it can be replaced alone.
	dir, _ := s.backup(t, siphon.BackupRequest{From: src, Selection: siphon.Objects{Tables: []string{"order_items"}}})
	step(t, "into a seeded database", func(t *testing.T) {
		dst := s.h.Seeded(t)
		s.query(t, dst, "DELETE FROM order_items WHERE id > 10")

		err := s.restoreErr(t, siphon.RestoreRequest{Dir: dir, To: dst})
		require.ErrorIs(t, err, siphon.ErrNotEmpty)
		require.EqualValues(t, 10, s.count(t, dst, "order_items"), "a refused restore wrote nothing")

		s.restore(t, siphon.RestoreRequest{Dir: dir, To: dst, Force: true})
		s.same(t, src, dst)
	})
}

func (s *suite) restoreMissing(t *testing.T) {
	src, missing := s.h.Seeded(t), s.h.Missing(t)
	dir, _ := s.backup(t, siphon.BackupRequest{From: src})
	if s.caps.Servers {
		require.ErrorIs(t, s.restoreErr(t, siphon.RestoreRequest{Dir: dir, To: missing}), siphon.ErrNoSuchDatabase)
	}
	if !s.caps.CreateDatabase {
		if !s.caps.Servers {
			require.ErrorIs(t, s.restoreErr(t, siphon.RestoreRequest{Dir: dir, To: missing}), siphon.ErrNoSuchDatabase)
		}
		return
	}
	req := siphon.RestoreRequest{Dir: dir, To: missing, CreateDatabase: s.caps.Servers}
	job, err := s.h.Client.PrepareRestore(s.ctx, req)
	require.NoError(t, err)
	require.Len(t, job.Pending, 1)
	require.Equal(t, siphon.ActionCreateDatabase, job.Pending[0].Kind)
	require.NoError(t, job.Close())
	require.False(t, s.exists(t, missing), "preparing made nothing")

	result := s.restore(t, req)
	require.True(t, hasNotice(result.Notices, siphon.NoticeCreatedDatabase))
	s.same(t, src, missing)
}

func (s *suite) recoveryBackup(t *testing.T) {
	src := s.h.Seeded(t)
	step(t, "over a seeded database", func(t *testing.T) { s.recoverSeeded(t, src) })

	// A destination that holds none of it has nothing to recover.
	step(t, "into an empty database", func(t *testing.T) {
		none := filepath.Join(t.TempDir(), "none")
		req := whole(src, s.h.Empty(t))
		req.RecoveryDir = none
		result := s.transfer(t, req)
		require.Nil(t, result.Recovery)
		_, err := s.h.Client.Runtime().Stat(none, false)
		require.Error(t, err)
	})
}

func (s *suite) recoverSeeded(t *testing.T, src engine.Target) {
	dst := s.h.Seeded(t)
	s.query(t, dst, "DELETE FROM order_items WHERE id > 7")
	recovery := filepath.Join(t.TempDir(), "recovery")

	// No table outside these two refers to them, so they can be replaced
	// alone.
	req := whole(src, dst)
	req.Selection = siphon.Objects{Tables: []string{"orders", "order_items"}}
	req.RecoveryDir = recovery
	id, err := key()
	require.NoError(t, err)
	req.EncryptFor = []age.Recipient{id.Recipient()}
	job, err := s.h.Client.PrepareTransfer(s.ctx, req)
	require.NoError(t, err)
	require.NotNil(t, job.Recovery)
	require.Equal(t, siphon.ActionRecoveryBackup, job.Pending[len(job.Pending)-1].Kind)
	_, err = s.h.Client.Runtime().Stat(recovery, false)
	require.Error(t, err, "preparing made the recovery backup")
	require.NoError(t, job.Close())

	result := s.transfer(t, req)
	require.NotNil(t, result.Recovery)
	require.NotNil(t, result.Recovery.Manifest)
	require.True(t, result.Recovery.Manifest.Encrypted)
	var tables []string
	for _, table := range result.Recovery.Manifest.Tables {
		tables = append(tables, table.String())
	}
	require.Equal(t, []string{"order_items", "orders"}, tables, "what the transfer replaced, and nothing else")
	s.same(t, src, dst)

	// The recovery backup holds the destination as it was.
	was := s.h.Empty(t)
	_, tables = s.restoreTables(t, recovery, src, was)
	require.ElementsMatch(t, tables, tableNames(s.inventory(t, was)))
	require.EqualValues(t, 7, s.count(t, was, "order_items"))
	require.EqualValues(t, 400, s.count(t, was, "orders"))

	// Rows only appended replace nothing.
	req = whole(src, dst)
	req.Content, req.RecoveryDir = engine.ContentDataAppend, filepath.Join(t.TempDir(), "append")
	job, err = s.h.Client.PrepareTransfer(s.ctx, req)
	require.NoError(t, err)
	require.Nil(t, job.Recovery)
	require.NoError(t, job.Close())
	// A recovery backup is written into a new directory only.
	req = whole(src, dst)
	req.RecoveryDir = recovery
	require.ErrorIs(t, s.prepareErr(t, req), siphon.ErrBackupExists)
}

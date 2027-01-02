// Package conformance is what every engine that moves data has to do, run
// the same way against each: the fake engine in unit tests, and each real
// engine against the development stack in its integration test.
//
// The cases work on the shop dataset (fixtures/<engine>/shop.sql): tables
// customers, products, orders and order_items, with 50, 30, 400 and 1200
// rows, created_at dated back from 2026-01-01. Each case makes its own
// source and destination databases through the Harness, so engines can share
// a server, and the cases run at once. Backups go in directories of the
// test's own (t.TempDir). What only one engine has (definers, events, NOT
// VALID keys) is that engine's own tests.
package conformance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

// Harness is an engine under the suite.
type Harness struct {
	// Client runs the cases; it has Engine among its engines, and Identities
	// for its private keys.
	Client *siphon.Client
	Engine engine.Engine
	// Seeded returns a new database that holds the shop, under a name no
	// other test uses. The harness removes it when t ends.
	Seeded func(t *testing.T) engine.Target
	// Empty returns a new empty database, as Seeded.
	Empty func(t *testing.T) engine.Target
	// Missing returns a target naming a database that does not exist, as
	// Seeded: a name on a server, or a path where no file is.
	Missing func(t *testing.T) engine.Target
	// DumpNeedle is text a dump of the shop's orders table holds.
	DumpNeedle string
	// TablesAlone: a move of some tables takes those tables and nothing
	// they need, neither the types their columns have nor the tables their
	// foreign keys point at, so it goes into a database that has those
	// already. PostgreSQL's pg_dump picks tables so.
	TablesAlone bool
	// Timeout bounds each case; a minute when zero.
	Timeout time.Duration
}

// ShopTables are the shop's tables.
var ShopTables = []string{"customers", "order_items", "orders", "products"}

// since is the start of the time window the cases filter by.
var since = time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)

// Run runs every case the engine's capabilities allow.
func Run(t *testing.T, h Harness) {
	caps := h.Engine.Caps()
	cases := []struct {
		name string
		run  func(*suite, *testing.T)
		when bool
	}{
		{"whole database, into an empty one and again over itself", (*suite).wholeDatabase, true},
		{"some tables", (*suite).someTables, true},
		{"structure only", (*suite).structureOnly, true},
		{"rows replaced", (*suite).rowsReplaced, true},
		{"rows appended", (*suite).rowsAppended, true},
		{"rows of some tables, the newest hundred", (*suite).newestHundred, true},
		{"a time window and a condition", (*suite).timeWindow, true},
		{"rows of particular tables", (*suite).rowsOfParticularTables, true},
		{"snapshot", (*suite).snapshot, caps.Snapshot},
		{"chunked data in parallel", (*suite).chunked, caps.ParallelData},
		{"into a file", (*suite).intoAFile, true},
		{"preparing writes nothing", (*suite).prepareWritesNothing, true},
		{"a missing database", (*suite).missingDatabase, true},
		{"refusals", (*suite).refusals, true},
		{"what the engine cannot do is refused before connecting", (*suite).capabilities, true},
		{"backup and restore, whole", (*suite).backupRoundTrip, true},
		{"an encrypted backup", (*suite).encryptedBackup, true},
		{"restore some tables, and a partial backup", (*suite).partialRestore, true},
		{"a snapshot backup is restored whole", (*suite).snapshotBackup, caps.Snapshot},
		{"a tampered backup is refused before connecting", (*suite).tamperedBackup, true},
		{"a restore into a database that is not empty is refused", (*suite).restoreNotEmpty, true},
		{"a restore into a missing database", (*suite).restoreMissing, true},
		{"a transfer backs up what it replaces first", (*suite).recoveryBackup, true},
	}
	for _, c := range cases {
		if !c.when {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			timeout := h.Timeout
			if timeout == 0 {
				timeout = time.Minute
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			c.run(&suite{h: h, ctx: ctx, caps: caps}, t)
		})
	}
}

type suite struct {
	h    Harness
	ctx  context.Context
	caps engine.Caps
}

// transfer prepares and runs a transfer, and requires every step done.
func (s *suite) transfer(t *testing.T, req siphon.TransferRequest) *siphon.TransferResult {
	t.Helper()
	job, err := s.h.Client.PrepareTransfer(s.ctx, req)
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

// prepareErr is the error preparing req gives.
func (s *suite) prepareErr(t *testing.T, req siphon.TransferRequest) error {
	t.Helper()
	job, err := s.h.Client.PrepareTransfer(s.ctx, req)
	if err == nil {
		_ = job.Close()
	}
	return err
}

func whole(from, to engine.Target) siphon.TransferRequest {
	return siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: to}}
}

func (s *suite) query(t *testing.T, on engine.Target, sql string) *siphon.QueryResult {
	t.Helper()
	result, err := s.h.Client.Query(s.ctx, siphon.QueryRequest{On: on, SQL: sql})
	require.NoError(t, err, sql)
	return result
}

func (s *suite) count(t *testing.T, on engine.Target, from string) int64 {
	t.Helper()
	return s.number(t, on, "SELECT COUNT(*) FROM "+from)
}

func (s *suite) number(t *testing.T, on engine.Target, sql string) int64 {
	t.Helper()
	result := s.query(t, on, sql)
	require.Len(t, result.Rows, 1, sql)
	n, err := strconv.ParseInt(strings.TrimSpace(result.Rows[0][0]), 10, 64)
	require.NoError(t, err, sql)
	return n
}

func (s *suite) rows(t *testing.T, on engine.Target, table string) [][]string {
	t.Helper()
	return s.query(t, on, "SELECT * FROM "+table+" ORDER BY 1").Rows
}

// same requires the tables to hold the same rows in both databases.
func (s *suite) same(t *testing.T, a, b engine.Target, tables ...string) {
	t.Helper()
	if len(tables) == 0 {
		tables = ShopTables
	}
	for _, table := range tables {
		require.Equal(t, s.rows(t, a, table), s.rows(t, b, table), table)
	}
}

func (s *suite) inventory(t *testing.T, on engine.Target) *engine.Inventory {
	t.Helper()
	inspection, err := s.h.Client.Inspect(s.ctx, on)
	require.NoError(t, err)
	require.NotNil(t, inspection.Inventory)
	return inspection.Inventory
}

func tableNames(inv *engine.Inventory) []string {
	names := []string{}
	for _, table := range inv.Tables {
		names = append(names, table.String())
	}
	return names
}

func hasNotice(notices []engine.Notice, code string) bool {
	for _, n := range notices {
		if n.Code == code {
			return true
		}
	}
	return false
}

func (s *suite) wholeDatabase(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	s.transfer(t, whole(src, dst))
	s.same(t, src, dst)
	s.transfer(t, whole(src, dst))
	s.same(t, src, dst)

	srcInv, dstInv := s.inventory(t, src), s.inventory(t, dst)
	require.ElementsMatch(t, tableNames(srcInv), tableNames(dstInv))
	require.Len(t, dstInv.Views, len(srcInv.Views))
	require.Len(t, dstInv.Triggers, len(srcInv.Triggers))
	require.Len(t, dstInv.Routines, len(srcInv.Routines))
	for _, table := range dstInv.Tables {
		if table.Name == "orders" {
			require.Equal(t, []string{"id"}, table.PrimaryKey)
		}
	}
}

func (s *suite) someTables(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	req := whole(src, dst)
	req.Selection = siphon.Objects{Tables: []string{"orders", "order_items"}}
	if s.h.TablesAlone {
		// What the two tables need is there, and they are not.
		s.transfer(t, whole(src, dst))
		s.query(t, dst, "DROP TABLE order_items")
		s.query(t, dst, "DROP TABLE orders")
		s.transfer(t, req)
		require.ElementsMatch(t, ShopTables, tableNames(s.inventory(t, dst)))
	} else {
		s.transfer(t, req)
		require.ElementsMatch(t, []string{"order_items", "orders"}, tableNames(s.inventory(t, dst)))
	}
	s.same(t, src, dst, "orders", "order_items")

	// Again, over what is there.
	s.transfer(t, req)
	s.same(t, src, dst, "orders", "order_items")
}

func (s *suite) structureOnly(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	req := whole(src, dst)
	req.Content = engine.ContentStructure
	s.transfer(t, req)
	require.ElementsMatch(t, ShopTables, tableNames(s.inventory(t, dst)))
	for _, table := range ShopTables {
		require.Zero(t, s.count(t, dst, table), table)
	}
}

func (s *suite) rowsReplaced(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	s.transfer(t, whole(src, dst))
	s.query(t, dst, "DELETE FROM order_items WHERE id > 10")
	require.EqualValues(t, 10, s.count(t, dst, "order_items"))

	req := whole(src, dst)
	req.Content = engine.ContentDataReplace
	req.Selection = siphon.Objects{Tables: []string{"orders", "order_items"}}
	s.transfer(t, req)
	s.same(t, src, dst)
}

func (s *suite) rowsAppended(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	structure := whole(src, dst)
	structure.Content = engine.ContentStructure
	s.transfer(t, structure)

	req := whole(src, dst)
	req.Content = engine.ContentDataAppend
	req.Selection = siphon.Objects{Tables: []string{"customers"}}
	req.Rows = siphon.Rows{Where: map[string]string{"customers": "id <= 25"}}
	result := s.transfer(t, req)
	require.True(t, hasNotice(result.Notices, siphon.NoticeRowsFiltered))
	require.EqualValues(t, 25, s.count(t, dst, "customers"))

	req.Rows = siphon.Rows{Where: map[string]string{"customers": "id > 25"}}
	s.transfer(t, req)
	s.same(t, src, dst, "customers")
}

func (s *suite) newestHundred(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	s.transfer(t, whole(src, dst))
	req := whole(src, dst)
	req.Content = engine.ContentDataReplace
	req.Selection = siphon.Objects{Tables: []string{"orders", "order_items"}}
	req.Rows = siphon.Rows{Limit: 100}
	result := s.transfer(t, req)
	require.True(t, hasNotice(result.Notices, siphon.NoticeRowsFiltered))

	for _, table := range []string{"orders", "order_items"} {
		newest := s.number(t, src, "SELECT MAX(id) FROM "+table)
		require.EqualValues(t, 100, s.count(t, dst, table), table)
		require.Equal(t, newest, s.number(t, dst, "SELECT MAX(id) FROM "+table), table)
		require.Equal(t, newest-99, s.number(t, dst, "SELECT MIN(id) FROM "+table), table)
	}
	require.EqualValues(t, 50, s.count(t, dst, "customers"), "a table not selected is left as it was")
}

func (s *suite) timeWindow(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	req := whole(src, dst)
	req.Rows = siphon.Rows{Since: since, TimeColumn: "created_at", Where: map[string]string{"products": "price < 50"}}
	result := s.transfer(t, req)
	require.True(t, hasNotice(result.Notices, siphon.NoticeNoTimeColumn))

	inWindow := "created_at >= '" + since.Format("2006-01-02 15:04:05") + "'"
	want := s.count(t, src, "orders WHERE "+inWindow)
	require.Positive(t, want)
	require.Less(t, want, s.count(t, src, "orders"))
	require.Equal(t, want, s.count(t, dst, "orders"))
	require.Equal(t, s.count(t, src, "order_items"), s.count(t, dst, "order_items"), "a table without the column is taken whole")
	require.Equal(t, s.count(t, src, "products WHERE price < 50 AND "+inWindow), s.count(t, dst, "products"))
}

func (s *suite) rowsOfParticularTables(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	req := whole(src, dst)
	req.Rows = siphon.Rows{
		Limit:       10,
		Limits:      map[string]int{"order_items": 25, "customers": 0, "orders": 0},
		TimeColumns: map[string]string{"orders": "created_at"},
		Windows:     map[string]siphon.Window{"orders": {Until: since}},
	}
	s.transfer(t, req)

	require.EqualValues(t, 10, s.count(t, dst, "products"), "the limit of every table")
	require.EqualValues(t, 25, s.count(t, dst, "order_items"), "a table's own limit")
	require.Equal(t, s.count(t, src, "customers"), s.count(t, dst, "customers"), "a table taken whole")
	want := s.count(t, src, "orders WHERE created_at < '"+since.Format("2006-01-02 15:04:05")+"'")
	require.Positive(t, want)
	require.Less(t, want, s.count(t, src, "orders"))
	require.Equal(t, want, s.count(t, dst, "orders"), "a table's own window")
}

func (s *suite) snapshot(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	req := whole(src, dst)
	req.Read, req.Jobs = engine.Snapshot{}, 8
	job, err := s.h.Client.PrepareTransfer(s.ctx, req)
	require.NoError(t, err)
	require.Len(t, job.Steps, 1)
	require.Equal(t, 1, job.Jobs)
	require.NoError(t, job.Close())

	result := s.transfer(t, req)
	require.Len(t, result.Steps, 1)
	s.same(t, src, dst)

	req.Rows = siphon.Rows{Limit: 5}
	require.ErrorIs(t, s.prepareErr(t, req), siphon.ErrInvalidRequest, "rows cannot be filtered in a snapshot")
}

func (s *suite) chunked(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	req := whole(src, dst)
	req.Read, req.Jobs = engine.PerTable{ChunkRows: 100}, 4
	result := s.transfer(t, req)
	chunks := 0
	for _, step := range result.Steps {
		if step.Covers.Table.Name == "order_items" && step.Chunk > 0 {
			chunks++
		}
	}
	require.Greater(t, chunks, 1, "the largest table moved as several chunks")
	require.Equal(t, 4, result.Jobs)
	s.same(t, src, dst)
}

func (s *suite) intoAFile(t *testing.T) {
	src := s.h.Seeded(t)
	rt := s.h.Client.Runtime()
	for _, name := range []string{"shop.sql", "shop.sql.gz", "shop.sql.zst"} {
		file := filepath.Join(t.TempDir(), name)
		req := siphon.TransferRequest{From: src, To: siphon.ToFile{Path: file}, Selection: siphon.Objects{Exclude: []string{"products"}}}
		result := s.transfer(t, req)
		dump, err := rt.ReadFile(file)
		require.NoError(t, err)
		require.NotEmpty(t, dump)
		if name == "shop.sql" {
			require.EqualValues(t, len(dump), result.Bytes)
			require.Contains(t, string(dump), s.h.DumpNeedle)
			require.Contains(t, string(dump), "customer50@example.com")
			if password, ok := src.Credential.(engine.Password); ok && password.Value != "" {
				require.NotContains(t, string(dump), password.Value)
			}
		} else {
			require.Less(t, int64(len(dump)), result.Bytes, "compressed")
		}
	}

	// A dump that fails part way leaves no file that looks whole.
	file := filepath.Join(t.TempDir(), "broken.sql")
	req := siphon.TransferRequest{From: src, To: siphon.ToFile{Path: file},
		Rows: siphon.Rows{Where: map[string]string{"orders": "no_such_column > 1"}}}
	job, err := s.h.Client.PrepareTransfer(s.ctx, req)
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	_, err = job.Run(s.ctx, nil)
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
	var failure *siphon.Failure
	require.ErrorAs(t, err, &failure)
	_, statErr := rt.Stat(file, false)
	require.Error(t, statErr, "the file of a failed dump is removed")
}

func (s *suite) prepareWritesNothing(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)
	s.transfer(t, whole(src, dst))
	s.query(t, dst, "DELETE FROM order_items")

	job, err := s.h.Client.PrepareTransfer(s.ctx, whole(src, dst))
	require.NoError(t, err)
	require.NotEmpty(t, job.Steps)
	require.Empty(t, job.Pending)
	require.NoError(t, job.Close())
	require.Zero(t, s.count(t, dst, "order_items"))

	// A closed job does not run.
	_, err = job.Run(s.ctx, nil)
	require.ErrorIs(t, err, siphon.ErrJobUsed)
}

func (s *suite) missingDatabase(t *testing.T) {
	src, missing := s.h.Seeded(t), s.h.Missing(t)

	// A missing source is refused, and reading it makes nothing.
	_, err := s.h.Client.Inspect(s.ctx, missing)
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	out := filepath.Join(t.TempDir(), "missing.sql")
	err = s.prepareErr(t, siphon.TransferRequest{From: missing, To: siphon.ToFile{Path: out}})
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	require.False(t, s.exists(t, missing), "reading made it")
	_, err = s.h.Client.Runtime().Stat(out, false)
	require.Error(t, err, "preparing wrote the file")

	if s.caps.Servers {
		err := s.prepareErr(t, whole(src, missing))
		require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
		if !s.caps.CreateDatabase {
			return
		}
	}
	if !s.caps.CreateDatabase {
		require.ErrorIs(t, s.prepareErr(t, whole(src, missing)), siphon.ErrNoSuchDatabase)
		return
	}
	req := siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: missing, CreateDatabase: true}}
	job, err := s.h.Client.PrepareTransfer(s.ctx, req)
	require.NoError(t, err)
	require.Len(t, job.Pending, 1)
	require.Equal(t, siphon.ActionCreateDatabase, job.Pending[0].Kind)
	require.NoError(t, job.Close())
	require.False(t, s.exists(t, missing), "preparing made nothing")

	result := s.transfer(t, req)
	require.True(t, hasNotice(result.Notices, siphon.NoticeCreatedDatabase))
	require.True(t, s.exists(t, missing))
	s.same(t, src, missing)
	s.createAndDrop(t, missing)
}

// createAndDrop drops there, a database that is there, and makes it again.
func (s *suite) createAndDrop(t *testing.T, there engine.Target) {
	t.Helper()
	client := s.h.Client
	if !s.caps.Servers {
		require.ErrorIs(t, client.CreateDatabase(s.ctx, there), engine.ErrUnsupported)
		require.ErrorIs(t, client.DropDatabase(s.ctx, there), engine.ErrUnsupported)
		return
	}
	readOnly, server := there, there
	readOnly.Policy.ReadOnly, server.Database = true, ""
	require.ErrorIs(t, client.DropDatabase(s.ctx, readOnly), siphon.ErrReadOnly)
	require.ErrorIs(t, client.DropDatabase(s.ctx, server), siphon.ErrNoDatabase)
	require.ErrorIs(t, client.CreateDatabase(s.ctx, there), siphon.ErrDatabaseExists)
	require.True(t, s.exists(t, there))

	require.NoError(t, client.DropDatabase(s.ctx, there))
	require.False(t, s.exists(t, there))
	require.ErrorIs(t, client.DropDatabase(s.ctx, there), siphon.ErrNoSuchDatabase)

	require.NoError(t, client.CreateDatabase(s.ctx, there))
	require.True(t, s.exists(t, there))
	made, err := client.Inspect(s.ctx, there)
	require.NoError(t, err)
	require.Empty(t, made.Inventory.Tables)
}

// exists reports whether t's database is there, without making it: on a
// server, whether the server lists it; for a file, whether the file is.
func (s *suite) exists(t *testing.T, target engine.Target) bool {
	t.Helper()
	if target.Address.Path != "" {
		_, err := s.h.Client.Runtime().Stat(target.Address.Path, true)
		return err == nil
	}
	server := target
	server.Database = ""
	inspection, err := s.h.Client.Inspect(s.ctx, server)
	require.NoError(t, err)
	for _, db := range inspection.Databases {
		if db.Name == target.Database {
			return true
		}
	}
	return false
}

func (s *suite) refusals(t *testing.T) {
	src, dst := s.h.Seeded(t), s.h.Empty(t)

	readOnly := dst
	readOnly.Policy.ReadOnly = true
	require.ErrorIs(t, s.prepareErr(t, whole(src, readOnly)), siphon.ErrReadOnly)

	req := whole(src, dst)
	req.Selection = siphon.Objects{Tables: []string{"orders", "no_such_table"}}
	err := s.prepareErr(t, req)
	require.ErrorIs(t, err, siphon.ErrNoSuchObject)
	require.ErrorContains(t, err, "no_such_table")

	require.ErrorIs(t, s.prepareErr(t, whole(src, src)), siphon.ErrSameDatabase)
	if src.Address.Host != "" {
		// The server says so when the address does not.
		again := src
		again.Address.Host = otherName(t, src.Address.Host)
		require.ErrorIs(t, s.prepareErr(t, whole(src, again)), siphon.ErrSameDatabase)
	}
	if src.Address.Path != "" {
		// A dump into the source's own file would empty it first.
		into := siphon.TransferRequest{From: src, To: siphon.ToFile{Path: src.Address.Path}}
		require.ErrorIs(t, s.prepareErr(t, into), siphon.ErrSameDatabase)
		require.Equal(t, int64(400), s.count(t, src, "orders"))
	}

	// Rows only go into tables that are there.
	req = whole(src, dst)
	req.Content = engine.ContentDataReplace
	require.ErrorIs(t, s.prepareErr(t, req), siphon.ErrNoSuchObject)

	// Nothing above wrote anything.
	require.Empty(t, tableNames(s.inventory(t, dst)))

	var opErr *siphon.OpError
	require.ErrorAs(t, s.prepareErr(t, whole(src, src)), &opErr)
	require.Equal(t, "transfer", opErr.Op)
}

// unreachable is t at an address nothing listens on, so a request that got
// as far as connecting would fail differently.
func unreachable(t engine.Target) engine.Target {
	if t.Address.Path != "" {
		t.Address.Path = filepath.Join(filepath.Dir(t.Address.Path), "no-such-dir", "never.db")
	} else {
		t.Address = engine.Address{Host: "192.0.2.1", Port: 1}
	}
	return t
}

func (s *suite) capabilities(t *testing.T) {
	src, dst := unreachable(s.h.Seeded(t)), unreachable(s.h.Empty(t))
	refused := func(t *testing.T, req siphon.TransferRequest, want error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		defer cancel()
		_, err := s.h.Client.PrepareTransfer(ctx, req)
		require.ErrorIs(t, err, want)
	}
	if !s.caps.Snapshot {
		req := whole(src, dst)
		req.Read = engine.Snapshot{}
		refused(t, req, engine.ErrUnsupported)
	}
	if !s.caps.Lock {
		req := whole(src, dst)
		req.Read = engine.PerTable{Lock: true}
		refused(t, req, engine.ErrUnsupported)
	} else {
		readOnly := src
		readOnly.Policy.ReadOnly = true
		req := whole(readOnly, dst)
		req.Read = engine.PerTable{Lock: true}
		refused(t, req, siphon.ErrReadOnly)
	}
	if !s.caps.ParallelData {
		req := whole(src, dst)
		req.Read = engine.PerTable{ChunkRows: 100}
		refused(t, req, engine.ErrUnsupported)
	}
	if !s.caps.Definers {
		req := whole(src, dst)
		req.KeepDefiner = true
		refused(t, req, engine.ErrUnsupported)
	}
	if !s.caps.CreateDatabase {
		refused(t, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst, CreateDatabase: true}}, engine.ErrUnsupported)
	}

	readOnly := dst
	readOnly.Policy.ReadOnly = true
	refused(t, whole(src, readOnly), siphon.ErrReadOnly)
	refused(t, whole(src, src), siphon.ErrSameDatabase)
	structure := whole(src, dst)
	structure.Content = engine.ContentStructure
	structure.Rows = siphon.Rows{Limit: 3}
	refused(t, structure, siphon.ErrInvalidRequest)
	refused(t, siphon.TransferRequest{From: src, To: siphon.ToFile{Path: "x.sql"}, Content: engine.ContentDataAppend}, siphon.ErrInvalidRequest)
	if s.caps.Servers {
		server := src
		server.Database = ""
		refused(t, whole(server, dst), siphon.ErrNoDatabase)
		limited := dst
		limited.Policy.Databases = []string{"only_this"}
		refused(t, whole(src, limited), siphon.ErrDatabaseNotAllowed)
	}
	other := dst
	other.Kind = "no-such-engine"
	refused(t, whole(src, other), engine.ErrUnsupported)
}

var unsafe = regexp.MustCompile(`[^a-z0-9_]+`)

// Name returns a database name for t that no other test has: the test
// binary's package and the test's name, cut down to letters, digits and
// underscores. The package is part of it because the packages' tests run
// at once and several have tests of the same name (TestStack_Postgres in
// ops and in mcp) on the same servers. A long name is cut to its start and
// end, with a hash of the whole between them, so two tests whose names
// differ only in the middle still differ.
func Name(t *testing.T, suffix string) string {
	whole := testPackage() + "/" + t.Name()
	name := unsafe.ReplaceAllString(strings.ToLower(whole), "_")
	name = strings.Trim(name, "_")
	if len(name) > 40 {
		sum := sha256.Sum256([]byte(whole))
		name = name[:20] + "_" + hex.EncodeToString(sum[:])[:8] + "_" + name[len(name)-10:]
	}
	return "t_" + name + "_" + suffix
}

// testPackage is the package whose test binary is running: go test names
// it PACKAGE.test.
func testPackage() string {
	base := filepath.Base(os.Args[0])
	base = strings.TrimSuffix(base, ".exe")
	return strings.TrimSuffix(base, ".test")
}

// otherName is another name of a host: its address, or for an address the
// same one written as IPv6 writes it.
func otherName(t *testing.T, host string) string {
	t.Helper()
	addresses, err := net.DefaultResolver.LookupHost(context.Background(), host)
	require.NoError(t, err)
	if addresses[0] == host {
		return "::ffff:" + host
	}
	return addresses[0]
}

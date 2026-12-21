package siphon

import (
	"context"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/stretchr/testify/require"
)

// refuseConnect fails a test that connects: what it checks is refused
// before anything connects.
type refuseConnect struct{ t *testing.T }

func (c refuseConnect) Connect(context.Context, engine.Target, engine.Need) (engine.Link, error) {
	c.t.Fatal("connected")
	return nil, nil
}

func checkingClient(t *testing.T, engines ...engine.Engine) *Client {
	t.Helper()
	sb := sandbox.NewSandbox(t, nil)
	if len(engines) == 0 {
		engines = []engine.Engine{fakeengine.New(fakeengine.Options{}), fakeengine.New(fakeengine.Options{Files: true})}
	}
	c, err := New(Options{Runtime: sb.Runtime(), Engines: engines, Connector: refuseConnect{t}})
	require.NoError(t, err)
	return c
}

var limitedSince = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestCheckTransfer(t *testing.T) {
	t.Parallel()
	c := checkingClient(t)
	src := engine.Target{Name: "src", Kind: fakeengine.Kind, Address: engine.Address{Host: "a"}, Database: "shop"}
	dst := engine.Target{Name: "dst", Kind: fakeengine.Kind, Address: engine.Address{Host: "b"}, Database: "shop"}
	to := func(t engine.Target) Destination { return ToDatabase{Target: t} }
	check := func(req TransferRequest) error {
		_, _, _, err := c.checkTransfer(&req)
		return err
	}

	require.NoError(t, check(TransferRequest{From: src, To: to(dst)}))
	otherDB := src
	otherDB.Database = "copy"
	require.NoError(t, check(TransferRequest{From: src, To: to(otherDB)}))
	// The same address behind an SSH host is another server.
	tunneled := src
	tunneled.Via = engine.SSHRoute{Host: "hop"}
	require.NoError(t, check(TransferRequest{From: src, To: to(tunneled)}))
	require.NoError(t, check(TransferRequest{From: src, To: ToFile{Path: "out.sql"}}))
	// The default port is filled in, so naming it changes nothing.
	samePort := src
	samePort.Address.Port = fakeengine.DefaultPort
	require.ErrorIs(t, check(TransferRequest{From: src, To: to(samePort)}), ErrSameDatabase)

	// A destination on a server without a database takes the source's.
	server := dst
	server.Database = ""
	req := TransferRequest{From: src, To: to(server)}
	_, got, _, err := c.checkTransfer(&req)
	require.NoError(t, err)
	require.Equal(t, "shop", got.Database)
	require.Equal(t, "shop", req.To.(ToDatabase).Target.Database)
	require.Equal(t, fakeengine.DefaultPort, got.Address.Port)
	server.Address = src.Address
	require.ErrorIs(t, check(TransferRequest{From: src, To: to(server)}), ErrSameDatabase)

	readOnly := dst
	readOnly.Policy.ReadOnly = true
	err = check(TransferRequest{From: src, To: to(readOnly)})
	require.ErrorIs(t, err, ErrReadOnly)
	require.ErrorContains(t, err, "dst is read-only")

	lockedSource := src
	lockedSource.Policy.ReadOnly = true
	require.NoError(t, check(TransferRequest{From: lockedSource, To: to(dst)}), "a read-only source is read")
	err = check(TransferRequest{From: lockedSource, To: ToFile{Path: "out.sql"}, Read: engine.PerTable{Lock: true}})
	require.ErrorIs(t, err, ErrReadOnly)
	require.ErrorContains(t, err, "locking its tables")

	limited := dst
	limited.Policy.Databases = []string{"app_*"}
	err = check(TransferRequest{From: src, To: to(limited)})
	require.ErrorIs(t, err, ErrDatabaseNotAllowed)
	require.ErrorContains(t, err, "shop is not one of the databases dst may use (app_*)")

	noDB := src
	noDB.Database = ""
	err = check(TransferRequest{From: noDB, To: to(dst)})
	require.ErrorIs(t, err, ErrNoDatabase)
	require.ErrorContains(t, err, "name one, as src:DATABASE")

	file := engine.Target{Name: "lite", Kind: fakeengine.FileKind, Address: engine.Address{Path: "/data/a.fake"}}
	require.ErrorIs(t, check(TransferRequest{From: src, To: to(file)}), engine.ErrUnsupported)
	require.ErrorIs(t, check(TransferRequest{From: file, To: to(file)}), ErrSameDatabase)
	respelt := file
	respelt.Address.Path = "/data/../data/a.fake"
	require.ErrorIs(t, check(TransferRequest{From: file, To: to(respelt)}), ErrSameDatabase)
	// A dump into the source's own file would empty it before reading it.
	err = check(TransferRequest{From: file, To: ToFile{Path: "/data/./a.fake"}})
	require.ErrorIs(t, err, ErrSameDatabase)
	require.ErrorContains(t, err, "/data/./a.fake is the source's own file")
	require.NoError(t, check(TransferRequest{From: file, To: ToFile{Path: "/data/a.sql"}}))
	viaFile := file
	viaFile.Via = engine.SSHRoute{Host: "hop"}
	require.ErrorIs(t, check(TransferRequest{From: viaFile, To: ToFile{Path: "x"}}), engine.ErrUnsupported)
	require.ErrorIs(t, check(TransferRequest{From: file, To: to(file), Read: engine.PerTable{ChunkRows: 10}}), engine.ErrUnsupported)

	for name, req := range map[string]TransferRequest{
		"no destination":        {From: src},
		"no file":               {From: src, To: ToFile{}},
		"append to a file":      {From: src, To: ToFile{Path: "x"}, Content: engine.ContentDataAppend},
		"unknown content":       {From: src, To: to(dst), Content: 9},
		"negative jobs":         {From: src, To: to(dst), Jobs: -1},
		"negative chunks":       {From: src, To: to(dst), Read: engine.PerTable{ChunkRows: -1}},
		"rows in a snapshot":    {From: src, To: to(dst), Read: engine.Snapshot{}, Rows: Rows{Limit: 1}},
		"rows with structure":   {From: src, To: to(dst), Content: engine.ContentStructure, Rows: Rows{Limit: 1}},
		"only with rows only":   {From: src, To: to(dst), Content: engine.ContentDataReplace, Selection: Only{Kinds: []ObjectKind{KindViews}}},
		"views with rows only":  {From: src, To: to(dst), Content: engine.ContentDataReplace, Selection: Objects{Views: IncludeYes}},
		"a bad pattern":         {From: src, To: to(dst), Selection: Objects{Tables: []string{"/(/"}}},
		"a window, no column":   {From: src, To: to(dst), Rows: Rows{Limit: 1, Since: limitedSince}},
		"a negative row limit":  {From: src, To: to(dst), Rows: Rows{Limit: -2}},
		"a negative chunk size": {From: src, To: ToFile{Path: "x"}, Read: engine.PerTable{ChunkRows: -5}},
	} {
		require.ErrorIs(t, check(req), ErrInvalidRequest, name)
	}

	unknown := src
	unknown.Kind = "oracle"
	require.ErrorIs(t, check(TransferRequest{From: unknown, To: to(dst)}), ErrUnknownEngine)
}

func TestCheckTransfer_Capabilities(t *testing.T) {
	t.Parallel()
	c := checkingClient(t, fakeengine.New(fakeengine.Options{
		NoSnapshot: true, NoLock: true, NoParallelData: true, NoCreateDatabase: true, NoDefiners: true,
	}))
	src := engine.Target{Name: "src", Kind: fakeengine.Kind, Address: engine.Address{Host: "a"}, Database: "shop"}
	dst := ToDatabase{Target: engine.Target{Name: "dst", Kind: fakeengine.Kind, Address: engine.Address{Host: "b"}, Database: "shop"}}
	for name, req := range map[string]TransferRequest{
		"snapshot":        {From: src, To: dst, Read: engine.Snapshot{}},
		"lock":            {From: src, To: dst, Read: engine.PerTable{Lock: true}},
		"chunks":          {From: src, To: dst, Read: engine.PerTable{ChunkRows: 100}},
		"definers":        {From: src, To: dst, KeepDefiner: true},
		"create database": {From: src, To: ToDatabase{Target: dst.Target, CreateDatabase: true}},
	} {
		_, _, _, err := c.checkTransfer(&req)
		require.ErrorIs(t, err, engine.ErrUnsupported, name)
	}
}

func TestJobCount(t *testing.T) {
	t.Parallel()
	c := checkingClient(t)
	parallel := engine.Caps{ParallelData: true}
	require.Equal(t, 6, c.jobCount(TransferRequest{Jobs: 6, To: ToDatabase{}}, parallel))
	require.Equal(t, 1, c.jobCount(TransferRequest{Jobs: 6, To: ToFile{Path: "x"}}, parallel), "one file is written in order")
	require.Equal(t, 1, c.jobCount(TransferRequest{Jobs: 6, To: ToDatabase{}, Read: engine.Snapshot{}}, parallel), "a snapshot is one step")
	require.Equal(t, 1, c.jobCount(TransferRequest{Jobs: 6, To: ToDatabase{}}, engine.Caps{}), "one writer")
	require.GreaterOrEqual(t, c.jobCount(TransferRequest{To: ToDatabase{}}, parallel), 1)
}

func TestSameDatabase(t *testing.T) {
	t.Parallel()
	a := engine.Target{Kind: engine.MariaDB, Address: engine.Address{Host: "db", Port: 3306}, Database: "shop"}
	require.True(t, sameDatabase(a, a))
	b := a
	b.Name = "another name for it"
	require.True(t, sameDatabase(a, b))
	b.Database = "copy"
	require.False(t, sameDatabase(a, b))
	b = a
	b.Via = engine.SSHRoute{Host: "hop"}
	require.False(t, sameDatabase(a, b))
	f := engine.Target{Kind: engine.SQLite, Address: engine.Address{Path: "/data/./a.db"}}
	g := engine.Target{Kind: engine.SQLite, Address: engine.Address{Path: "/data/a.db"}}
	require.True(t, sameDatabase(f, g))
}

func TestNew(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	_, err := New(Options{Runtime: sb.Runtime()})
	require.ErrorContains(t, err, "connector")
	e := fakeengine.New(fakeengine.Options{})
	_, err = New(Options{Runtime: sb.Runtime(), Connector: refuseConnect{t}, Engines: []engine.Engine{e, e}})
	require.ErrorContains(t, err, "two engines")
	c, err := New(Options{Runtime: sb.Runtime(), Connector: refuseConnect{t}, Engines: []engine.Engine{e}})
	require.NoError(t, err)
	require.Same(t, sb.Runtime(), c.Runtime())
	got, err := c.Engine(fakeengine.Kind)
	require.NoError(t, err)
	require.Same(t, e, got)
	_, err = c.Engine(engine.MariaDB)
	require.ErrorIs(t, err, ErrUnknownEngine)
}

package siphon_test

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/stretchr/testify/require"
)

const password = "hunter2-fake"

// stack is a fake server and a client of it.
type stack struct {
	client *siphon.Client
	server *fakeengine.Server
}

func newStack(t *testing.T, opts ...func(*siphon.Options)) *stack {
	t.Helper()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	server, err := fakeengine.StartServer(fakeengine.ServerOptions{Password: password})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	options := siphon.Options{
		Runtime: rt, Engines: []engine.Engine{fakeengine.New(fakeengine.Options{})},
		Connector: connect.Direct(rt), LookPath: fakeengine.LookPath,
	}
	for _, opt := range opts {
		opt(&options)
	}
	client, err := siphon.New(options)
	require.NoError(t, err)
	return &stack{client: client, server: server}
}

func (s *stack) target(name, database string) engine.Target {
	return engine.Target{
		Name: name, Kind: fakeengine.Kind, Address: s.server.Address(), User: "app", Database: database,
		Credential: engine.Password{Value: password},
	}
}

// unreachable is a target where nothing listens, for what must be refused
// before connecting.
func unreachable(database string) engine.Target {
	return engine.Target{Name: "nowhere", Kind: fakeengine.Kind, Address: engine.Address{Host: "192.0.2.1", Port: 1}, Database: database}
}

func TestPing(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()

	result, err := s.client.Ping(ctx, s.target("dev", "shop"))
	require.NoError(t, err)
	require.Equal(t, "dev", result.Target)
	require.Equal(t, fakeengine.Kind, result.Engine)
	require.Equal(t, "fake 1.0", result.Version)

	// A server is pinged without a database.
	_, err = s.client.Ping(ctx, s.target("dev", ""))
	require.NoError(t, err)

	wrong := s.target("dev", "shop")
	wrong.Credential = engine.Password{Value: "wrong"}
	_, err = s.client.Ping(ctx, wrong)
	require.ErrorContains(t, err, "access denied")
	var opErr *siphon.OpError
	require.ErrorAs(t, err, &opErr)
	require.Equal(t, "ping", opErr.Op)
	require.Equal(t, "dev", opErr.Target)
	require.Equal(t, "ping dev: access denied for user app", err.Error())

	_, err = s.client.Ping(ctx, engine.Target{Kind: "oracle"})
	require.ErrorIs(t, err, siphon.ErrUnknownEngine)
}

// diagnosing is a connector whose links have something to say about a
// connection that failed, as an SSH host that refused a forward does.
type diagnosing struct {
	engine.Connector
	said string
}

type diagnosedLink struct {
	engine.Link
	said string
}

func (l diagnosedLink) Diagnostic() string { return l.said }

func (d diagnosing) Connect(ctx context.Context, t engine.Target, need engine.Need) (engine.Link, error) {
	link, err := d.Connector.Connect(ctx, t, need)
	if err != nil {
		return nil, err
	}
	return diagnosedLink{link, d.said}, nil
}

func TestPing_SaysWhatTheCarrierSaid(t *testing.T) {
	t.Parallel()
	const said = "channel 3: open failed: connect failed"
	s := newStack(t, func(o *siphon.Options) { o.Connector = diagnosing{o.Connector, said} })
	_, err := s.client.Ping(context.Background(), s.target("dev", "missing"))
	require.ErrorContains(t, err, "missing: database does not exist (connection: "+said+")")

	// What the error says already is not said again.
	s = newStack(t, func(o *siphon.Options) { o.Connector = diagnosing{o.Connector, "missing: database does not exist"} })
	_, err = s.client.Ping(context.Background(), s.target("dev", "missing"))
	require.ErrorContains(t, err, "missing: database does not exist")
	require.NotContains(t, err.Error(), "(connection:")
}

func TestInspect(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	s.server.Put("app_one", fakeengine.NewDB())
	s.server.Put("mysql", fakeengine.NewDB())
	ctx := context.Background()

	inspection, err := s.client.Inspect(ctx, s.target("dev", "shop"))
	require.NoError(t, err)
	require.Equal(t, "shop", inspection.Database)
	require.Equal(t, "fake 1.0", inspection.Version)
	require.Len(t, inspection.Inventory.Tables, 4)
	require.Nil(t, inspection.Databases)

	// A server lists the databases it holds that the target may use.
	server := s.target("dev", "")
	server.Policy.Databases = []string{"shop", "app_*"}
	inspection, err = s.client.Inspect(ctx, server)
	require.NoError(t, err)
	require.Nil(t, inspection.Inventory)
	var names []string
	for _, db := range inspection.Databases {
		names = append(names, db.Name)
	}
	require.Equal(t, []string{"app_one", "shop"}, names)

	// A database it may not use is refused before connecting.
	limited := unreachable("mysql")
	limited.Policy.Databases = []string{"shop"}
	_, err = s.client.Inspect(ctx, limited)
	require.ErrorIs(t, err, siphon.ErrDatabaseNotAllowed)
}

func TestQuery(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()
	shop := s.target("dev", "shop")
	count := func() string {
		result, err := s.client.Query(ctx, siphon.QueryRequest{On: shop, SQL: "SELECT COUNT(*) FROM orders"})
		require.NoError(t, err)
		return result.Rows[0][0]
	}

	result, err := s.client.Query(ctx, siphon.QueryRequest{On: shop, SQL: "SELECT id, status FROM orders ORDER BY 1", MaxRows: 2})
	require.NoError(t, err)
	require.Equal(t, "dev", result.On)
	require.False(t, result.ReadOnly)
	require.Equal(t, []string{"id", "status"}, result.Columns)
	require.Equal(t, [][]string{{"1", "paid"}, {"2", "shipped"}}, result.Rows)
	require.True(t, result.Truncated)

	// Read-only rests on the server: a statement that writes and does not
	// look it is refused there, and nothing changes.
	_, err = s.client.Query(ctx, siphon.QueryRequest{On: shop, SQL: "CALL purge(orders)", ReadOnly: true})
	require.ErrorContains(t, err, "read-only transaction")
	require.Equal(t, "400", count())
	// A target that is read-only is always queried so.
	readOnly := shop
	readOnly.Policy.ReadOnly = true
	_, err = s.client.Query(ctx, siphon.QueryRequest{On: readOnly, SQL: "CALL purge(orders)"})
	require.ErrorContains(t, err, "read-only transaction")
	result, err = s.client.Query(ctx, siphon.QueryRequest{On: readOnly, SQL: "SELECT 1"})
	require.NoError(t, err)
	require.True(t, result.ReadOnly)

	// A statement that plainly writes is turned away before connecting.
	plain := unreachable("shop")
	plain.Policy.ReadOnly = true
	_, err = s.client.Query(ctx, siphon.QueryRequest{On: plain, SQL: "DELETE FROM orders"})
	require.ErrorIs(t, err, siphon.ErrReadOnly)

	result, err = s.client.Query(ctx, siphon.QueryRequest{On: shop, SQL: "DELETE FROM orders WHERE id > 100"})
	require.NoError(t, err)
	require.EqualValues(t, 300, result.Affected)
	require.Equal(t, "100", count())

	_, err = s.client.Query(ctx, siphon.QueryRequest{On: shop, SQL: "SELECT 1; DELETE FROM orders"})
	require.ErrorContains(t, err, "one statement at a time")
	require.Equal(t, "100", count())
	_, err = s.client.Query(ctx, siphon.QueryRequest{On: shop, SQL: "  "})
	require.ErrorIs(t, err, siphon.ErrInvalidRequest)
	_, err = s.client.Query(ctx, siphon.QueryRequest{On: shop, SQL: "SELECT 1", MaxRows: -1})
	require.ErrorIs(t, err, siphon.ErrInvalidRequest)
}

func TestExecute(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()
	shop := s.target("dev", "shop")
	const count = "SELECT COUNT(*) FROM orders"
	run := func(statements ...string) (*siphon.ExecuteResult, error) {
		return s.client.Execute(ctx, siphon.ExecuteRequest{On: shop, Statements: statements})
	}

	// What a statement did before one that fails is undone.
	_, err := run("DELETE FROM orders WHERE id > 100", "DELETE FROM nowhere", count)
	var failed *siphon.StatementError
	require.ErrorAs(t, err, &failed)
	require.Equal(t, 2, failed.Statement)
	require.False(t, failed.Kept)
	require.ErrorContains(t, err, "execute dev: statement 2: ")

	result, err := run(count, "DELETE FROM orders WHERE id > 100", count)
	require.NoError(t, err)
	require.Equal(t, "dev", result.On)
	require.Len(t, result.Results, 3)
	require.Equal(t, "400", result.Results[0].Rows[0][0])
	require.EqualValues(t, 300, result.Results[1].Affected)
	require.Equal(t, "100", result.Results[2].Rows[0][0])

	readOnly := unreachable("shop")
	readOnly.Policy.ReadOnly = true
	_, err = s.client.Execute(ctx, siphon.ExecuteRequest{On: readOnly, Statements: []string{"SELECT 1"}})
	require.ErrorIs(t, err, siphon.ErrReadOnly)
	for _, statements := range [][]string{nil, {"SELECT 1", "  "}, {"SELECT 1", "commit"}, {"/* so */ BEGIN", "SELECT 1"}} {
		_, err = s.client.Execute(ctx, siphon.ExecuteRequest{On: unreachable("shop"), Statements: statements})
		require.ErrorIs(t, err, siphon.ErrInvalidRequest, statements)
	}
	for _, o := range []engine.ExecuteOptions{{MaxRows: -1}, {MaxBytes: -1}, {Timeout: -1}} {
		_, err = s.client.Execute(ctx, siphon.ExecuteRequest{On: unreachable("shop"), Statements: []string{"SELECT 1"}, ExecuteOptions: o})
		require.ErrorIs(t, err, siphon.ErrInvalidRequest)
	}
}

func TestTransfer_PasswordStaysInPrivateFiles(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("src", fakeengine.Shop())
	s.server.Put("dst", fakeengine.NewDB())
	ctx := context.Background()

	job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")}})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	for _, step := range job.Steps {
		require.NotContains(t, strings.Join(append(step.Dump.Args, step.Dump.Env...), " "), password)
		require.Contains(t, strings.Join(step.Dump.Args, " "), engine.FileRef("fake-dump.pass"))
	}
	var mu sync.Mutex
	var events []engine.Event
	result, err := job.Run(ctx, func(e engine.Event) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	})
	require.NoError(t, err)
	for _, e := range events {
		if e.Err != nil {
			require.NotContains(t, e.Err.Error(), password)
		}
	}
	started, finished := 0, 0
	for _, e := range events {
		switch e.Kind {
		case engine.EventStarted:
			started++
		case engine.EventFinished:
			finished++
			require.Equal(t, engine.StatusDone, e.Status)
		}
		require.Equal(t, len(job.Steps), e.Total)
	}
	require.Equal(t, len(job.Steps), started)
	require.Equal(t, len(job.Steps), finished)
	require.Equal(t, len(job.Steps), len(result.Steps))
	require.Positive(t, result.Bytes)
	for _, login := range s.server.Logins() {
		require.Equal(t, password, login.Password, "every login, the tools' too, had the password")
	}

	_, err = job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrJobUsed)
}

func TestTransfer_ContinueOnErrorNamesWhatFailed(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("src", fakeengine.Shop())
	s.server.Put("dst", fakeengine.NewDB())
	ctx := context.Background()

	req := siphon.TransferRequest{
		From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")},
		Rows:            siphon.Rows{Where: map[string]string{"orders": "nope > 1"}},
		ContinueOnError: true,
	}
	job, err := s.client.PrepareTransfer(ctx, req)
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	result, err := job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
	var failure *siphon.Failure
	require.ErrorAs(t, err, &failure)
	require.Len(t, failure.Steps, 1)
	require.Equal(t, "orders", failure.Steps[0].Covers.Table.Name)
	require.Equal(t, engine.Phase("data"), failure.Steps[0].Phase)
	var toolErr *siphon.ToolError
	require.ErrorAs(t, err, &toolErr)
	require.Contains(t, toolErr.Stderr, "no column nope")

	statuses := map[engine.Status]int{}
	for _, step := range result.Steps {
		statuses[step.Status]++
	}
	require.Equal(t, 1, statuses[engine.StatusFailed])
	require.Zero(t, statuses[engine.StatusSkipped], "nothing comes after the orders data that depends on it")
	dst, _ := s.server.Get("dst")
	require.Len(t, dst.Tables["customers"].Rows, 50)
	require.Empty(t, dst.Tables["orders"].Rows)
}

// A load that quotes the statement it failed on, rows and all, is reduced
// by the engine before the error is reported.
func TestTransfer_ToolErrorsAreReduced(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("src", fakeengine.Shop())
	dst := fakeengine.Shop()
	delete(dst.Tables, "customers")
	s.server.Put("dst", dst)
	ctx := context.Background()

	// Rows appended into tables that hold them already.
	job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{
		From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")},
		Content: engine.ContentDataAppend, Selection: siphon.Objects{Tables: []string{"orders"}},
	})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	_, err = job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
	require.ErrorContains(t, err, "duplicate key 1 in orders")
	require.NotContains(t, err.Error(), "in statement", "the statement and its row are not in the error")

	// Rows into a table that is not there are refused before anything runs.
	_, err = s.client.PrepareTransfer(ctx, siphon.TransferRequest{
		From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")},
		Content: engine.ContentDataReplace, Selection: siphon.Objects{Tables: []string{"customers"}},
	})
	require.ErrorIs(t, err, siphon.ErrNoSuchObject)
}

func TestTransfer_AMissingToolIsANoticeUntilItRuns(t *testing.T) {
	t.Parallel()
	s := newStack(t, func(o *siphon.Options) {
		o.LookPath = func(name string) (string, error) {
			if name == fakeengine.LoadTool {
				return "", errors.New("not installed")
			}
			return fakeengine.LookPath(name)
		}
	})
	s.server.Put("src", fakeengine.Shop())
	s.server.Put("dst", fakeengine.NewDB())
	ctx := context.Background()
	job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")}})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	require.Contains(t, job.Notices, engine.Notice{Code: siphon.NoticeToolMissing, Subject: fakeengine.LoadTool, Text: job.Notices[0].Text})
	_, err = job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrToolNotFound)
	dst, _ := s.server.Get("dst")
	require.True(t, dst.IsEmpty())

	// A tool path the target names is used.
	target := s.target("dst", "dst")
	self, err := fakeengine.LookPath(fakeengine.DumpTool)
	require.NoError(t, err)
	target.Tools = map[string]string{fakeengine.LoadTool: self}
	job, err = s.client.PrepareTransfer(ctx, siphon.TransferRequest{From: s.target("src", "src"), To: siphon.ToDatabase{Target: target}})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	require.Empty(t, job.Notices)
	_, err = job.Run(ctx, nil)
	require.NoError(t, err)
}

// A tool installed only under another of its names is found by it, when
// the engine says it goes by it.
func TestTransfer_ToolAliases(t *testing.T) {
	t.Parallel()
	look := func(name string) (string, error) {
		if name == fakeengine.DumpTool {
			return "", errors.New("not installed")
		}
		if name == "old-fake-dump" {
			name = fakeengine.DumpTool
		}
		return fakeengine.LookPath(name)
	}
	for _, aliased := range []bool{false, true} {
		s := newStack(t, func(o *siphon.Options) {
			o.LookPath = look
			if aliased {
				o.Engines = []engine.Engine{fakeengine.New(fakeengine.Options{
					ToolAliases: map[string][]string{fakeengine.DumpTool: {"old-fake-dump"}},
				})}
			}
		})
		s.server.Put("src", fakeengine.Shop())
		s.server.Put("dst", fakeengine.NewDB())
		ctx := context.Background()
		job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")}})
		require.NoError(t, err)
		_, err = job.Run(ctx, nil)
		if aliased {
			require.Empty(t, job.Notices)
			require.NoError(t, err)
			dst, _ := s.server.Get("dst")
			require.Len(t, dst.Tables["orders"].Rows, 400)
		} else {
			require.Equal(t, siphon.NoticeToolMissing, job.Notices[0].Code)
			require.ErrorIs(t, err, siphon.ErrToolNotFound)
		}
		require.NoError(t, job.Close())
	}
}

func TestTransfer_IntoAServerTakesTheSourcesName(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	other, err := fakeengine.StartServer(fakeengine.ServerOptions{Password: password})
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	s.server.Put("shop", fakeengine.Shop())
	ctx := context.Background()
	server := engine.Target{Name: "other", Kind: fakeengine.Kind, Address: other.Address(), User: "app", Credential: engine.Password{Value: password}}

	_, err = s.client.PrepareTransfer(ctx, siphon.TransferRequest{From: s.target("src", "shop"), To: siphon.ToDatabase{Target: server}})
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	require.ErrorContains(t, err, "other has no database shop (it can be created)")

	job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{From: s.target("src", "shop"), To: siphon.ToDatabase{Target: server, CreateDatabase: true}})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	require.Equal(t, []siphon.Action{{Kind: siphon.ActionCreateDatabase, Subject: "shop", Text: "database shop does not exist on other and will be created"}}, job.Pending)
	_, ok := other.Get("shop")
	require.False(t, ok, "preparing makes nothing")
	result, err := job.Run(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, siphon.NoticeCreatedDatabase, result.Notices[len(result.Notices)-1].Code)
	created, ok := other.Get("shop")
	require.True(t, ok)
	require.Equal(t, "utf8mb4", created.Charset, "made like the source")
	require.Len(t, created.Tables["order_items"].Rows, 1200)
}

func TestTransfer_DefinersAndKinds(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("src", fakeengine.Shop())
	s.server.Put("dst", fakeengine.NewDB())
	s.server.Put("kept", fakeengine.NewDB())
	ctx := context.Background()
	run := func(req siphon.TransferRequest) {
		t.Helper()
		job, err := s.client.PrepareTransfer(ctx, req)
		require.NoError(t, err)
		defer func() { _ = job.Close() }()
		_, err = job.Run(ctx, nil)
		require.NoError(t, err)
	}

	// Only views, in a step of their own.
	run(siphon.TransferRequest{From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")},
		Selection: siphon.Only{Kinds: []siphon.ObjectKind{siphon.KindViews}}})
	dst, _ := s.server.Get("dst")
	require.Empty(t, dst.Tables)
	require.Len(t, dst.Views, 1)
	require.Empty(t, dst.Views["order_totals"].Definer, "definers are stripped unless kept")

	run(siphon.TransferRequest{From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("kept", "kept")}, KeepDefiner: true})
	kept, _ := s.server.Get("kept")
	require.Equal(t, fakeengine.ShopDefiner, kept.Views["order_totals"].Definer)
	require.Equal(t, fakeengine.ShopDefiner, kept.Routines["cancel_order"].Definer)
}

func TestTransfer_Interrupted(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("src", fakeengine.Shop())
	s.server.Put("dst", fakeengine.NewDB())
	ctx, cancel := context.WithCancel(context.Background())
	job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", "dst")}})
	require.NoError(t, err)
	defer func() { _ = job.Close() }()
	cancel()
	result, err := job.Run(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
	for _, step := range result.Steps {
		require.Equal(t, engine.StatusSkipped, step.Status)
	}
}

// A file engine's target is a path in the runtime, and the database is
// made where it is when it is missing.
func TestTransfer_FileEngine(t *testing.T) {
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
	dst := engine.Target{Name: "dst", Kind: fakeengine.FileKind, Address: engine.Address{Path: "/data/new/dst.fake"}}

	ctx := context.Background()
	job, err := client.PrepareTransfer(ctx, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})
	require.NoError(t, err)
	require.Len(t, job.Pending, 1)
	require.Equal(t, 1, job.Jobs, "a file has one writer")
	_, err = rt.Stat("/data/new/dst.fake", false)
	require.Error(t, err, "preparing made nothing")
	_, err = job.Run(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, job.Close())
	dstHost, err := rt.HostPath("/data/new/dst.fake")
	require.NoError(t, err)
	db, err := fakeengine.ReadFile(dstHost)
	require.NoError(t, err)
	require.Len(t, db.Tables["orders"].Rows, 400)
}

// A file that appeared after preparing is not written into.
func TestTransfer_AFileThatAppeared(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	client, err := siphon.New(siphon.Options{
		Runtime: rt, Engines: []engine.Engine{fakeengine.New(fakeengine.Options{Files: true})},
		Connector: connect.Direct(rt), LookPath: fakeengine.LookPath,
	})
	require.NoError(t, err)
	file := func(path string) (engine.Target, string) {
		host, err := rt.HostPath(path)
		require.NoError(t, err)
		return engine.Target{Kind: fakeengine.FileKind, Address: engine.Address{Path: path}}, host
	}
	src, srcHost := file("/src.fake")
	dst, dstHost := file("/dst.fake")
	require.NoError(t, fakeengine.WriteFile(srcHost, fakeengine.Shop()))
	ctx := context.Background()
	job, err := client.PrepareTransfer(ctx, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	require.NoError(t, fakeengine.WriteFile(dstHost, fakeengine.NewDB()))
	_, err = job.Run(ctx, nil)
	require.ErrorIs(t, err, siphon.ErrDestinationChanged)
	db, err := fakeengine.ReadFile(dstHost)
	require.NoError(t, err)
	require.Empty(t, db.Tables)
}

// A dump file is replaced only by a whole one.
func TestTransfer_IntoAFileThatIsThere(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("src", fakeengine.Shop())
	ctx := context.Background()
	rt := s.client.Runtime()
	require.NoError(t, rt.WriteFile("/dumps/d.sql", []byte("last night's"), 0o644))
	run := func(req siphon.TransferRequest) error {
		req.From, req.To = s.target("src", "src"), siphon.ToFile{Path: "/dumps/d.sql"}
		job, err := s.client.PrepareTransfer(ctx, req)
		require.NoError(t, err)
		defer func() { require.NoError(t, job.Close()) }()
		_, err = job.Run(ctx, nil)
		return err
	}
	bad := siphon.Rows{Where: map[string]string{"orders": "nope > 1"}}

	require.ErrorIs(t, run(siphon.TransferRequest{Rows: bad}), siphon.ErrTransferFailed)
	data, err := rt.ReadFile("/dumps/d.sql")
	require.NoError(t, err)
	require.Equal(t, "last night's", string(data))

	require.NoError(t, run(siphon.TransferRequest{}))
	whole, err := rt.ReadFile("/dumps/d.sql")
	require.NoError(t, err)
	require.Contains(t, string(whole), "create-table")
	info, err := rt.Stat("/dumps/d.sql", false)
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o600), info.Mode().Perm(), "a dump is the user's alone")

	require.ErrorIs(t, run(siphon.TransferRequest{Rows: bad, ContinueOnError: true}), siphon.ErrTransferFailed)
	part, err := rt.ReadFile("/dumps/d.sql")
	require.NoError(t, err)
	require.Less(t, len(part), len(whole))
	entries, err := rt.ReadDir("/dumps")
	require.NoError(t, err)
	require.Len(t, entries, 1, "nothing half written is left")
}

// What a caller does to a job's fields does not change what runs.
func TestTransfer_AJobIsItsOwn(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	s.server.Put("src", fakeengine.Shop())
	ctx := context.Background()
	job, err := s.client.PrepareTransfer(ctx, siphon.TransferRequest{From: s.target("src", "src"), To: siphon.ToFile{Path: "/d.sql"}})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	job.Jobs = 8
	for i := range job.Steps {
		clear(job.Steps[i].Dump.Args)
	}
	result, err := job.Run(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.Jobs)
}

// A file that is read must be there: opening it would make an empty
// database, and a dump into it would empty it before it is read.
func TestFileEngine_SourceFiles(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	client, err := siphon.New(siphon.Options{
		Runtime: rt, Engines: []engine.Engine{fakeengine.New(fakeengine.Options{Files: true})},
		Connector: connect.Direct(rt), LookPath: fakeengine.LookPath,
	})
	require.NoError(t, err)
	ctx := context.Background()

	typo := engine.Target{Name: "typo", Kind: fakeengine.FileKind, Address: engine.Address{Path: "/data/typo.fake"}}
	dst := engine.Target{Name: "dst", Kind: fakeengine.FileKind, Address: engine.Address{Path: "/data/dst.fake"}}
	_, err = client.PrepareTransfer(ctx, siphon.TransferRequest{From: typo, To: siphon.ToDatabase{Target: dst}})
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	require.ErrorContains(t, err, "typo has no database file /data/typo.fake")
	_, err = client.PrepareTransfer(ctx, siphon.TransferRequest{From: typo, To: siphon.ToFile{Path: "/data/out.sql"}})
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	_, err = client.Inspect(ctx, typo)
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	_, err = client.Ping(ctx, typo)
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	_, err = client.Query(ctx, siphon.QueryRequest{On: typo, SQL: "SELECT 1"})
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	for _, path := range []string{"/data/typo.fake", "/data/dst.fake", "/data/out.sql"} {
		_, err = rt.Stat(path, false)
		require.ErrorIs(t, err, fs.ErrNotExist, "%s was made", path)
	}

	host, err := rt.HostPath("/data/src.fake")
	require.NoError(t, err)
	require.NoError(t, fakeengine.WriteFile(host, fakeengine.Shop()))
	src := engine.Target{Name: "src", Kind: fakeengine.FileKind, Address: engine.Address{Path: "/data/src.fake"}}
	for _, path := range []string{"/data/src.fake", "/data/./src.fake"} {
		_, err = client.PrepareTransfer(ctx, siphon.TransferRequest{From: src, To: siphon.ToFile{Path: path}})
		require.ErrorIs(t, err, siphon.ErrSameDatabase, path)
	}
	db, err := fakeengine.ReadFile(host)
	require.NoError(t, err)
	require.Len(t, db.Tables["orders"].Rows, 400, "the source is untouched")
}

// counting is a connector that records what each link was asked for, and
// which are still open.
type counting struct {
	engine.Connector
	mu    sync.Mutex
	needs []engine.Need
	open  map[int]bool
}

type countedLink struct {
	engine.Link
	c *counting
	n int
}

func (l countedLink) Close() error {
	l.c.mu.Lock()
	delete(l.c.open, l.n)
	l.c.mu.Unlock()
	return l.Link.Close()
}

func (c *counting) Connect(ctx context.Context, t engine.Target, need engine.Need) (engine.Link, error) {
	link, err := c.Connector.Connect(ctx, t, need)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil {
		c.open = map[int]bool{}
	}
	c.needs = append(c.needs, engine.Need{Database: need.Database, Tools: need.Tools})
	c.open[len(c.needs)-1] = true
	return countedLink{Link: link, c: c, n: len(c.needs) - 1}, nil
}

func (c *counting) take() (needs []engine.Need, open []int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	needs, c.needs = c.needs, nil
	for n := range c.open {
		open = append(open, n)
	}
	slices.Sort(open)
	c.open = nil
	return needs, open
}

// An existing destination takes one connection. Its server is asked for only
// when the database is missing and is to be made.
func TestTransfer_DestinationConnections(t *testing.T) {
	t.Parallel()
	var conn *counting
	s := newStack(t, func(o *siphon.Options) { conn = &counting{Connector: o.Connector}; o.Connector = conn })
	s.server.Put("src", fakeengine.Shop())
	s.server.Put("dst", fakeengine.NewDB())
	ctx := context.Background()
	prepare := func(database string, create bool) (*siphon.Job, error) {
		return s.client.PrepareTransfer(ctx, siphon.TransferRequest{
			From: s.target("src", "src"), To: siphon.ToDatabase{Target: s.target("dst", database), CreateDatabase: create},
		})
	}
	src, dst := engine.Need{Database: "src", Tools: true}, engine.Need{Database: "dst", Tools: true}
	missing := engine.Need{Database: "new", Tools: true}

	for _, create := range []bool{false, true} {
		job, err := prepare("dst", create)
		require.NoError(t, err)
		needs, open := conn.take()
		require.Equal(t, []engine.Need{src, dst}, needs)
		require.Equal(t, []int{0, 1}, open)
		require.NoError(t, job.Close())
	}

	_, err := prepare("new", false)
	require.ErrorIs(t, err, siphon.ErrNoSuchDatabase)
	needs, open := conn.take()
	require.Equal(t, []engine.Need{src, missing}, needs)
	require.Empty(t, open, "a refused transfer leaves nothing open")

	job, err := prepare("new", true)
	require.NoError(t, err)
	needs, open = conn.take()
	require.Equal(t, []engine.Need{src, missing, {}}, needs, "the server makes the database, and runs no tools")
	require.Equal(t, []int{0, 1, 2}, open)
	_, err = job.Run(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, job.Close())
	made, ok := s.server.Get("new")
	require.True(t, ok)
	require.Len(t, made.Tables["orders"].Rows, 400)
}

// What the engine makes of the dump tool's version against the server's is
// a notice of the plan, once however many steps run the tool.
func TestTransfer_ChecksItsTool(t *testing.T) {
	t.Parallel()
	s := newStack(t)
	newer, err := fakeengine.StartServer(fakeengine.ServerOptions{Password: password, Version: "fake 2.0"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = newer.Close() })
	newer.Put("shop", fakeengine.Shop())
	from := s.target("src", "shop")
	from.Address = newer.Address()
	job, err := s.client.PrepareTransfer(context.Background(), siphon.TransferRequest{From: from, To: siphon.ToFile{Path: "/out.sql"}})
	require.NoError(t, err)
	defer func() { require.NoError(t, job.Close()) }()
	require.Greater(t, len(job.Steps), 1)
	require.Len(t, job.Notices, 1)
	require.Equal(t, engine.NoticeToolOlder, job.Notices[0].Code)
}

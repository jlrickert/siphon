package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/agent"
	"github.com/jlrickert/siphon/config"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/mcp"
	"github.com/jlrickert/siphon/ops"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// The fake engine's tools are this test binary, run again.
func TestMain(m *testing.M) {
	fakeengine.RunToolIfAsked()
	os.Exit(m.Run())
}

const password = "hunter2-fake"

var testNow = time.Date(2026, 12, 21, 10, 30, 15, 0, time.UTC)

// as makes a fake engine pass for a kind the configuration knows.
type as struct {
	engine.Engine
	kind engine.Kind
}

func (a as) Kind() engine.Kind { return a.kind }

// harness is the MCP server over ops on a fake server, with a
// configuration in a sandbox.
type harness struct {
	t      *testing.T
	sb     *sandbox.Sandbox
	rt     *toolkit.Runtime
	ops    *ops.Ops
	server *fakeengine.Server
	svc    *config.Service
}

func newHarness(t *testing.T, opts ...func(*ops.Options)) *harness {
	t.Helper()
	sb := sandbox.NewSandbox(t, nil, sandbox.WithClock(testNow))
	rt := sb.Runtime()
	server, err := fakeengine.StartServer(fakeengine.ServerOptions{Password: password, Version: "fake 9.9"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	wd, err := rt.Getwd()
	require.NoError(t, err)
	svc, err := config.NewService(rt, wd)
	require.NoError(t, err)
	options := ops.Options{
		Runtime: rt, Config: svc, LookPath: fakeengine.LookPath,
		Engines: []engine.Engine{
			as{fakeengine.New(fakeengine.Options{}), engine.MariaDB},
			as{fakeengine.New(fakeengine.Options{Files: true}), engine.SQLite},
		},
	}
	for _, opt := range opts {
		opt(&options)
	}
	o, err := ops.New(options)
	require.NoError(t, err)
	h := &harness{t: t, sb: sb, rt: rt, ops: o, server: server, svc: svc}
	h.config("")
	return h
}

// config writes the user's configuration: the connections the tests use,
// then extra.
func (h *harness) config(extra string) {
	h.t.Helper()
	addr := h.server.Address()
	cfg := fmt.Sprintf(`default_connection: dev
connections:
  dev:
    engine: mariadb
    host: %[1]s
    port: %[2]d
    user: app
    password: %[3]s
  dst:
    engine: mariadb
    host: %[1]s
    port: %[2]d
    user: app
    password_env: DST_PASSWORD
  ro:
    engine: mariadb
    host: %[1]s
    port: %[2]d
    user: app
    password: %[3]s
    database: shop
    readonly: true
  hidden:
    engine: mariadb
    host: db.internal.example
    user: secretive_user
    ssh:
      host: bastion.example
      user: jumper
  file:
    engine: sqlite
    path: data/app.db
`, addr.Host, addr.Port, password)
	require.NoError(h.t, h.rt.Set("DST_PASSWORD", password))
	path := h.svc.Paths.UserConfig()
	require.NoError(h.t, h.rt.Mkdir(filepath.Dir(path), 0o755, true))
	require.NoError(h.t, h.rt.WriteFile(path, []byte(cfg+extra), 0o600))
}

// client connects a client to a new MCP server over the in-memory
// transport. progress, when not nil, is told every progress notification.
func (h *harness) client(opts mcp.Options, progress func(*sdk.ProgressNotificationParams)) *sdk.ClientSession {
	h.t.Helper()
	return connect(h.t, mcp.NewServer(h.ops, opts), progress)
}

func connect(t *testing.T, server *sdk.Server, progress func(*sdk.ProgressNotificationParams)) *sdk.ClientSession {
	t.Helper()
	serverSide, clientSide := sdk.NewInMemoryTransports()
	ss, err := server.Connect(context.Background(), serverSide, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ss.Close() })
	var copts *sdk.ClientOptions
	if progress != nil {
		copts = &sdk.ClientOptions{ProgressNotificationHandler: func(_ context.Context, req *sdk.ProgressNotificationClientRequest) {
			progress(req.Params)
		}}
	}
	session, err := sdk.NewClient(&sdk.Implementation{Name: "test-client", Version: "0.1"}, copts).Connect(context.Background(), clientSide, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return c
}

// reply is what a tool call returned: its structured content, its text,
// and whether it failed.
type reply struct {
	Failed bool
	Text   string
	Raw    json.RawMessage
}

// call calls a tool. With a progress token when token is not nil.
func call(t *testing.T, session *sdk.ClientSession, tool string, arguments map[string]any, token ...any) reply {
	t.Helper()
	params := &sdk.CallToolParams{Name: tool, Arguments: arguments}
	if len(token) > 0 {
		params.SetProgressToken(token[0])
	}
	result, err := session.CallTool(ctx(t), params)
	require.NoError(t, err, tool)
	require.NotEmpty(t, result.Content, tool)
	text, ok := result.Content[0].(*sdk.TextContent)
	require.True(t, ok)
	r := reply{Failed: result.IsError, Text: text.Text}
	if result.StructuredContent != nil {
		raw, err := json.Marshal(result.StructuredContent)
		require.NoError(t, err)
		r.Raw = raw
	}
	return r
}

// ok calls a tool that must succeed, and reads its structured content into
// a value of type T.
func ok[T any](t *testing.T, session *sdk.ClientSession, tool string, arguments map[string]any, token ...any) T {
	t.Helper()
	r := call(t, session, tool, arguments, token...)
	require.False(t, r.Failed, "%s: %s", tool, r.Text)
	require.NotNil(t, r.Raw, "%s returns structured content", tool)
	require.JSONEq(t, string(r.Raw), r.Text, "the text is the structured content")
	var v T
	require.NoError(t, json.Unmarshal(r.Raw, &v), string(r.Raw))
	return v
}

// envelope is ops' JSON envelope of a failed call.
type envelope struct {
	Version int             `json:"siphon"`
	Op      string          `json:"op"`
	OK      bool            `json:"ok"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    ops.Code `json:"code"`
		Op      string   `json:"op"`
		Message string   `json:"message"`
	} `json:"error"`
}

// fails calls a tool that must fail with ops' error of code.
func fails(t *testing.T, session *sdk.ClientSession, tool string, arguments map[string]any, code ops.Code) envelope {
	t.Helper()
	r := call(t, session, tool, arguments)
	require.True(t, r.Failed, "%s should fail: %s", tool, r.Text)
	var env envelope
	require.NoError(t, json.Unmarshal([]byte(r.Text), &env), r.Text)
	require.Nil(t, r.Raw, "a failure is no result: the output schema is the result's")
	require.Equal(t, ops.EnvelopeVersion, env.Version)
	require.False(t, env.OK)
	require.NotNil(t, env.Error, r.Text)
	require.Equal(t, code, env.Error.Code, env.Error.Message)
	require.NotEmpty(t, env.Error.Message)
	return env
}

// refused calls a tool with input its schema does not allow.
func refused(t *testing.T, session *sdk.ClientSession, tool string, arguments map[string]any) string {
	t.Helper()
	r := call(t, session, tool, arguments)
	require.True(t, r.Failed, "%s should be refused: %s", tool, r.Text)
	return r.Text
}

func rowsOf(t *testing.T, s *fakeengine.Server, database, table string) int {
	t.Helper()
	db, ok := s.Get(database)
	require.True(t, ok, "no database %s", database)
	tb, ok := db.Tables[table]
	require.True(t, ok, "no table %s in %s", table, database)
	return len(tb.Rows)
}

// shortDir is a directory for sockets, whose paths must be short.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "siphon-mcp-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// sessions stands in for the agent: each session is a socket that passes
// connections on to a fake server that asks for no password, as the
// agent's sessions are logged in already. Nothing here approves anything
// for a real agent.
type sessions struct {
	server engine.Address
	dir    string
	waits  []agent.State
	err    error

	mu      sync.Mutex
	asked   []agent.SessionRequest
	counter int
}

func (s *sessions) Session(_ context.Context, req agent.SessionRequest, onState func(agent.State)) (ops.AgentSession, error) {
	s.mu.Lock()
	s.asked = append(s.asked, req)
	s.counter++
	n := s.counter
	s.mu.Unlock()
	for _, st := range s.waits {
		onState(st)
	}
	if s.err != nil {
		return nil, s.err
	}
	path := filepath.Join(s.dir, fmt.Sprintf("s%d", n))
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.pass(c)
		}
	}()
	return &session{l: l, path: path}, nil
}

func (s *sessions) pass(c net.Conn) {
	defer func() { _ = c.Close() }()
	up, err := net.Dial("tcp", net.JoinHostPort(s.server.Host, fmt.Sprint(s.server.Port)))
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); done <- struct{}{} }()
	<-done
}

func (s *sessions) requests() []agent.SessionRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]agent.SessionRequest(nil), s.asked...)
}

type session struct {
	l    net.Listener
	path string
	once sync.Once
}

func (x *session) Socket() string { return x.path }
func (x *session) Close() error {
	x.once.Do(func() { _ = x.l.Close() })
	return nil
}

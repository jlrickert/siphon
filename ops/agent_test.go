package ops_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/siphon/agent"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/ops"
	"github.com/jlrickert/siphon/secret"
	"github.com/stretchr/testify/require"
)

// cheap keeps a new vault's key fast to derive in tests.
var cheap = secret.Params{Time: 1, Memory: 64, Threads: 1}

func withCheapVault(o *ops.Options) { o.VaultParams = cheap }

// answers is a person at a terminal who answers each prompt in turn.
type answers struct {
	mu      sync.Mutex
	replies []string
	prompts []string
}

func (a *answers) ask(prompt string) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prompts = append(a.prompts, prompt)
	if len(a.replies) == 0 {
		return nil, errors.New("test: nothing more to answer")
	}
	r := a.replies[0]
	a.replies = a.replies[1:]
	return []byte(r), nil
}

func asking(replies ...string) (ops.Invocation, *answers) {
	a := &answers{replies: replies}
	inv := reads
	inv.AskSecret = a.ask
	return inv, a
}

// shortDir is a directory for sockets, whose paths must be short.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "siphon-ops-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestSecret_SetListRemove(t *testing.T) {
	t.Parallel()
	h := newHarness(t, withCheapVault)
	h.config(`  vaulted:
    engine: mariadb
    host: db.example
    user: app
    secret: shop
`)
	require.NoError(t, h.rt.Set(ops.EnvVault, "secrets/vault"))

	_, err := h.ops.SecretList(ctx(t), reads, ops.SecretListRequest{})
	requireCode(t, err, ops.CodeNoVault)

	// Nobody to ask: nothing is read, nothing made.
	_, err = h.ops.SecretSet(ctx(t), reads, ops.SecretSetRequest{Name: "shop", For: "vaulted"})
	requireCode(t, err, ops.CodeNoTerminal)
	_, err = h.rt.Stat("secrets/vault", false)
	require.Error(t, err)

	inv, a := asking("pass phrase", "pass phrase", "s3cret")
	r, err := h.ops.SecretSet(ctx(t), inv, ops.SecretSetRequest{Name: "shop", For: "vaulted", Policy: "once"})
	require.NoError(t, err)
	require.True(t, r.Created)
	require.True(t, r.Used, "vaulted names this entry")
	require.Equal(t, secret.PolicyOnce, r.Policy)
	require.Equal(t, "db.example", r.Bound.Host)
	require.Equal(t, 7, r.Bound.Port, "the engine's port is filled in")
	require.Equal(t, "secrets/vault", r.Vault)
	require.Len(t, a.prompts, 3)
	require.Contains(t, a.prompts[0], "A new vault at secrets/vault")
	require.Contains(t, a.prompts[2], "Password of shop, for ")
	info, err := h.rt.Stat("secrets/vault", false)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// The password is only in the vault, sealed.
	data, err := h.rt.ReadFile("secrets/vault")
	require.NoError(t, err)
	require.NotContains(t, string(data), "s3cret")

	// A second entry, for a connection with a password_env that is unset:
	// the binding needs none.
	h.rt.Unset("DST_PASSWORD")
	inv, _ = asking("pass phrase", "other")
	r, err = h.ops.SecretSet(ctx(t), inv, ops.SecretSetRequest{Name: "dst", For: "dst"})
	require.NoError(t, err)
	require.False(t, r.Created)
	require.False(t, r.Used)
	require.Equal(t, secret.PolicyAsk, r.Policy)

	inv, _ = asking("pass phrase")
	list, err := h.ops.SecretList(ctx(t), inv, ops.SecretListRequest{})
	require.NoError(t, err)
	require.Len(t, list.Entries, 2)

	inv, _ = asking("wrong")
	_, err = h.ops.SecretList(ctx(t), inv, ops.SecretListRequest{})
	requireCode(t, err, ops.CodeWrongPassphrase)

	inv, _ = asking("pass phrase")
	_, err = h.ops.SecretRemove(ctx(t), inv, ops.SecretRemoveRequest{Name: "dst"})
	require.NoError(t, err)
	inv, _ = asking("pass phrase")
	_, err = h.ops.SecretRemove(ctx(t), inv, ops.SecretRemoveRequest{Name: "dst"})
	requireCode(t, err, ops.CodeNoEntry)
}

func TestSecret_SetRefuses(t *testing.T) {
	t.Parallel()
	h := newHarness(t, withCheapVault)
	h.config("")
	require.NoError(t, h.rt.Set(ops.EnvVault, "vault"))
	for name, req := range map[string]ops.SecretSetRequest{
		"no name":    {For: "dev"},
		"bad name":   {Name: "a b", For: "dev"},
		"no for":     {Name: "x"},
		"bad policy": {Name: "x", For: "dev", Policy: "sometimes"},
	} {
		inv, _ := asking("p", "p", "pw")
		_, err := h.ops.SecretSet(ctx(t), inv, req)
		requireCode(t, err, ops.CodeInvalid)
		require.NotEmpty(t, name)
	}
	inv, _ := asking("p", "p", "pw")
	_, err := h.ops.SecretSet(ctx(t), inv, ops.SecretSetRequest{Name: "x", For: "nosuch"})
	requireCode(t, err, ops.CodeNoConnection)

	// A file has no server to log in to.
	inv, _ = asking("p", "p", "pw")
	_, err = h.ops.SecretSet(ctx(t), inv, ops.SecretSetRequest{Name: "x", For: "file"})
	require.Error(t, err)

	inv, _ = asking("p", "q")
	_, err = h.ops.SecretSet(ctx(t), inv, ops.SecretSetRequest{Name: "x", For: "dev"})
	requireCode(t, err, ops.CodeInvalid)
	require.ErrorContains(t, err, "differ")

	inv, _ = asking("p", "p", "")
	_, err = h.ops.SecretSet(ctx(t), inv, ops.SecretSetRequest{Name: "x", For: "dev"})
	requireCode(t, err, ops.CodeInvalid)
	_, err = h.rt.Stat("vault", false)
	require.Error(t, err, "nothing was kept")
}

// sessions stands in for the agent: each session is a socket that passes
// connections on to a fake server that asks for no password, as the
// agent's sessions are logged in already.
type sessions struct {
	t       *testing.T
	server  engine.Address
	dir     string
	waits   []agent.State
	err     error
	mu      sync.Mutex
	asked   []agent.SessionRequest
	open    int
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
	s.mu.Lock()
	s.open++
	s.mu.Unlock()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.pass(c)
		}
	}()
	return &session{s: s, l: l, path: path}, nil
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

func (s *sessions) stillOpen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open
}

type session struct {
	s    *sessions
	l    net.Listener
	path string
	once sync.Once
}

func (x *session) Socket() string { return x.path }
func (x *session) Close() error {
	x.once.Do(func() {
		_ = x.l.Close()
		x.s.mu.Lock()
		x.s.open--
		x.s.mu.Unlock()
	})
	return nil
}

func agentHarness(t *testing.T) (*harness, *sessions, *fakeengine.Server) {
	t.Helper()
	open, err := fakeengine.StartServer(fakeengine.ServerOptions{Version: "fake 9.9"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = open.Close() })
	s := &sessions{t: t, server: open.Address(), dir: shortDir(t)}
	h := newHarness(t, func(o *ops.Options) { o.Sessions = s })
	h.config(fmt.Sprintf(`  vaulted:
    engine: mariadb
    host: %s
    port: %d
    user: app
    secret: shop
`, open.Address().Host, open.Address().Port))
	return h, s, open
}

func TestAgentConnector(t *testing.T) {
	t.Parallel()
	h, s, open := agentHarness(t)
	open.Put("shop", fakeengine.Shop())
	h.server.Put("shop", fakeengine.Shop())

	inv := reads
	inv.CommandLine = "siphon conn test vaulted"
	inv.Via = "test"
	r, err := h.ops.Ping(ctx(t), inv, ops.PingRequest{Targets: []string{"vaulted:shop"}})
	require.NoError(t, err)
	require.True(t, r.Connections[0].OK)
	asked := s.requests()
	require.Len(t, asked, 1)
	require.Equal(t, "shop", asked[0].Entry)
	require.Equal(t, "shop", asked[0].Database)
	require.Nil(t, asked[0].Target.Credential, "the agent is sent the address, not the credential")
	require.Equal(t, open.Address().Port, asked[0].Target.Address.Port)
	require.Contains(t, asked[0].Purpose, "siphon conn test vaulted")
	require.Contains(t, asked[0].Purpose, "(test)")
	for _, login := range open.Logins() {
		require.True(t, login.Preauthenticated)
		require.Empty(t, login.Password)
	}
	require.Equal(t, 0, s.stillOpen(), "every session is closed")

	// A transfer whose destination is in the vault: its tools use the
	// session's socket too.
	out, err := h.ops.Transfer(ctx(t), writes, ops.TransferRequest{From: "dev:shop", To: "vaulted:copy", CreateDatabase: true})
	require.NoError(t, err)
	require.Empty(t, out.Failed())
	db, ok := open.Get("copy")
	require.True(t, ok)
	require.Len(t, db.Tables["orders"].Rows, 400)
	require.Equal(t, 0, s.stillOpen())
	for _, req := range s.requests()[1:] {
		require.Contains(t, req.Purpose, "siphon test")
	}
}

func TestAgentConnector_Waits(t *testing.T) {
	t.Parallel()
	h, s, open := agentHarness(t)
	open.Put("shop", fakeengine.Shop())
	until := testNow.Add(time.Minute)
	s.waits = []agent.State{{For: "locked", Until: until}, {For: "asking", Until: until}}

	var waits []ops.Wait
	inv := reads
	inv.OnWait = func(w ops.Wait) { waits = append(waits, w) }
	_, err := h.ops.Inspect(ctx(t), inv, ops.InspectRequest{Target: "vaulted:shop"})
	require.NoError(t, err)
	require.Len(t, waits, 3)
	require.Equal(t, ops.WaitUnlock, waits[0].For)
	require.Equal(t, ops.WaitApproval, waits[1].For)
	require.Equal(t, ops.WaitDone, waits[2].For)
	require.NoError(t, waits[2].Err)
	require.Equal(t, "shop", waits[0].Entry)

	waits = nil
	s.err = &agent.Error{Code: agent.CodeRefused, Message: "refused"}
	_, err = h.ops.Inspect(ctx(t), inv, ops.InspectRequest{Target: "vaulted:shop"})
	requireCode(t, err, ops.CodeAgentRefused)
	require.Equal(t, ops.WaitDone, waits[len(waits)-1].For)
	require.Error(t, waits[len(waits)-1].Err)

	s.waits = nil
	s.err = fmt.Errorf("dial: %w", agent.ErrNotRunning)
	_, err = h.ops.Inspect(ctx(t), inv, ops.InspectRequest{Target: "vaulted:shop"})
	requireCode(t, err, ops.CodeAgentNotRunning)
	require.ErrorContains(t, err, "siphon agent start")
}

// approver answers no, and keeps what it was shown.
type approver struct {
	mu      sync.Mutex
	prompts []broker.Prompt
}

func (a *approver) Approve(_ context.Context, p broker.Prompt) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prompts = append(a.prompts, p)
	return false, nil
}

func (a *approver) shown() []broker.Prompt {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]broker.Prompt(nil), a.prompts...)
}

// TestAgent runs a real agent in the test, on a socket of its own, with an
// approver written here. Its sessions log in with the database's own
// protocol, which the fake server does not speak; asking for one is
// refused before it gets that far.
func TestAgent(t *testing.T) {
	t.Parallel()
	h := newHarness(t, withCheapVault)
	h.config(`  vaulted:
    engine: mariadb
    host: db.example
    user: app
    secret: shop
`)
	socket := filepath.Join(shortDir(t), "agent.sock")
	require.NoError(t, h.rt.Set(ops.EnvAgentSocket, socket))
	require.NoError(t, h.rt.Set(ops.EnvVault, "vault"))

	_, err := h.ops.AgentStatus(ctx(t), reads, ops.AgentRequest{})
	requireCode(t, err, ops.CodeAgentNotRunning)

	inv, _ := asking("pass phrase", "pass phrase", "s3cret")
	_, err = h.ops.SecretSet(ctx(t), inv, ops.SecretSetRequest{Name: "shop", For: "vaulted"})
	require.NoError(t, err)

	approve := &approver{}
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- h.ops.AgentRun(context.Background(), reads, ops.AgentRunRequest{Wait: time.Minute}, ops.AgentRunOptions{
			Approver: approve, Ready: func(socket, _ string) { ready <- socket },
		})
	}()
	require.Equal(t, socket, <-ready)
	require.Eventually(t, func() bool {
		_, err := h.ops.AgentStatus(ctx(t), reads, ops.AgentRequest{})
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)

	st, err := h.ops.AgentStatus(ctx(t), reads, ops.AgentRequest{})
	require.NoError(t, err)
	require.True(t, st.Locked)
	require.Equal(t, socket, st.Socket)

	// A second agent on the same socket is refused.
	err = h.ops.AgentRun(ctx(t), reads, ops.AgentRunRequest{}, ops.AgentRunOptions{})
	require.Error(t, err)
	require.ErrorContains(t, err, "already running")

	inv, _ = asking("wrong")
	_, err = h.ops.AgentUnlock(ctx(t), inv, ops.AgentRequest{})
	requireCode(t, err, ops.CodeAgentBadPassword)
	_, err = h.ops.AgentUnlock(ctx(t), reads, ops.AgentRequest{})
	requireCode(t, err, ops.CodeNoTerminal)
	inv, _ = asking("pass phrase")
	_, err = h.ops.AgentUnlock(ctx(t), inv, ops.AgentRequest{})
	require.NoError(t, err)

	st, err = h.ops.AgentStatus(ctx(t), reads, ops.AgentRequest{})
	require.NoError(t, err)
	require.False(t, st.Locked)
	require.Len(t, st.Entries, 1)
	require.Equal(t, "shop", st.Entries[0].Name)

	// The entry asks every time, and the test's approver says no. The
	// person is shown what the caller says it is for.
	ask := reads
	ask.CommandLine = "siphon inspect vaulted"
	_, err = h.ops.Inspect(ctx(t), ask, ops.InspectRequest{Target: "vaulted:shop"})
	requireCode(t, err, ops.CodeAgentRefused)
	prompts := approve.shown()
	require.Len(t, prompts, 1)
	require.Contains(t, prompts[0].Text, "siphon inspect vaulted")

	_, err = h.ops.AgentLock(ctx(t), reads, ops.AgentRequest{})
	require.NoError(t, err)
	st, err = h.ops.AgentStatus(ctx(t), reads, ops.AgentRequest{})
	require.NoError(t, err)
	require.True(t, st.Locked)

	_, err = h.ops.AgentStop(ctx(t), reads, ops.AgentRequest{})
	require.NoError(t, err)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the agent did not stop")
	}
}

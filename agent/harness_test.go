package agent_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/cli-toolkit/clock"
	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/agent"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/secret"
	"github.com/stretchr/testify/require"
)

// cheap keeps the tests fast; the format is the same.
var cheap = secret.Params{Time: 1, Memory: 64, Threads: 1}

var passphrase = []byte("correct horse")

// The vault every test starts with: dev needs no yes, prod asks every time
// and is bound through an SSH host, once asks once per unlock.
var (
	devTarget  = engine.Target{Name: "dev", Kind: engine.PostgreSQL, Address: engine.Address{Host: "127.0.0.1", Port: 5432}, User: "dev"}
	prodTarget = engine.Target{Name: "prod", Kind: engine.MariaDB, Address: engine.Address{Host: "db.internal", Port: 3306}, User: "app",
		Via: engine.SSHRoute{Host: "bastion", Port: 22, User: "deploy", IdentityFile: "~/.ssh/id_prod"}}
	onceTarget = engine.Target{Name: "once", Kind: engine.MariaDB, Address: engine.Address{Host: "127.0.0.1", Port: 3306}, User: "app"}
)

const (
	devPassword  = "devpass-0001"
	prodPassword = "prodpass-0002"
	oncePassword = "oncepass-0003"
)

func bind(t *testing.T, target engine.Target) secret.Binding {
	t.Helper()
	b, err := secret.BindingFor(target)
	require.NoError(t, err)
	return b
}

func writeVault(t *testing.T, rt *toolkit.Runtime, pass []byte, entries map[string]secret.Entry) {
	t.Helper()
	v, err := secret.New(pass, cheap)
	require.NoError(t, err)
	for name, e := range entries {
		require.NoError(t, v.Set(name, e))
	}
	data, err := v.Seal()
	require.NoError(t, err)
	require.NoError(t, rt.WriteFile("vault", data, 0o600))
}

func baseEntries(t *testing.T) map[string]secret.Entry {
	return map[string]secret.Entry{
		"dev":  {Bound: bind(t, devTarget), Password: []byte(devPassword), Policy: secret.PolicyAllow},
		"prod": {Bound: bind(t, prodTarget), Password: []byte(prodPassword)},
		"once": {Bound: bind(t, onceTarget), Password: []byte(oncePassword), Policy: secret.PolicyOnce},
	}
}

// approver answers as it is told, and keeps what it was shown.
type approver struct {
	mu      sync.Mutex
	yes     bool
	err     error
	block   bool // wait for the context to end
	asked   chan struct{}
	prompts []broker.Prompt
}

func newApprover(yes bool) *approver { return &approver{yes: yes, asked: make(chan struct{}, 16)} }

func (a *approver) Approve(ctx context.Context, p broker.Prompt) (bool, error) {
	a.mu.Lock()
	a.prompts = append(a.prompts, p)
	yes, err, block := a.yes, a.err, a.block
	a.mu.Unlock()
	a.asked <- struct{}{}
	if block {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return yes, err
}

func (a *approver) set(yes bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.yes, a.err = yes, err
}

func (a *approver) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.prompts)
}

func (a *approver) last() broker.Prompt {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.prompts[len(a.prompts)-1]
}

// logBuffer collects the audit log.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// shortDir is a directory for sockets: a socket's path is short, and the
// test's own directory may not be.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "siphon-agent-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type harness struct {
	t      *testing.T
	rt     *toolkit.Runtime
	clock  *clock.TestClock
	agent  *agent.Agent
	client *agent.Client
	log    *logBuffer
	socket string
	served chan error
}

// start runs an agent on a socket of its own, with the base vault, and
// returns a client of it. opts may set the approver, hopper and wait.
func start(t *testing.T, opts agent.Options) *harness {
	t.Helper()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	writeVault(t, rt, passphrase, baseEntries(t))
	dir := shortDir(t)
	h := &harness{t: t, rt: rt, log: &logBuffer{}, socket: filepath.Join(dir, "agent", "agent.sock"), served: make(chan error, 1)}
	tc, ok := rt.Clock().(*clock.TestClock)
	require.True(t, ok, "the sandbox's clock is a test clock")
	h.clock = tc

	opts.Runtime, opts.Vault, opts.Socket = rt, "vault", h.socket
	opts.SessionDir = dir
	opts.Logger = slog.New(slog.NewTextHandler(h.log, nil))
	if opts.Wait == 0 {
		opts.Wait = time.Minute
	}
	a, err := agent.New(opts)
	require.NoError(t, err)
	h.agent = a
	ctx, cancel := context.WithCancel(context.Background())
	go func() { h.served <- a.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-h.served:
			if err != nil {
				t.Errorf("the agent stopped with %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the agent did not stop")
		}
		// No password is ever in the log.
		for _, p := range []string{devPassword, prodPassword, oncePassword, string(passphrase)} {
			if bytes.Contains([]byte(h.log.String()), []byte(p)) {
				t.Errorf("the audit log holds a password: %s", h.log.String())
			}
		}
	})
	h.client = agent.NewClient(h.socket)
	require.Eventually(t, func() bool { return broker.Running(h.socket) }, 5*time.Second, 5*time.Millisecond)
	return h
}

func (h *harness) unlock() {
	h.t.Helper()
	require.NoError(h.t, h.client.Unlock(context.Background(), passphrase))
}

// session asks for a session to target's database shop with entry.
func (h *harness) session(entry string, target engine.Target, onState func(agent.State)) (*agent.Session, error) {
	return h.client.Session(context.Background(), agent.SessionRequest{
		Entry: entry, Target: target, Database: "shop", Purpose: "siphon transfer dev:shop prod:shop",
	}, onState)
}

func code(t *testing.T, err error) agent.Code {
	t.Helper()
	var e *agent.Error
	require.True(t, errors.As(err, &e), "not an agent error: %v", err)
	return e.Code
}

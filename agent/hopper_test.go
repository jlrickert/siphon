package agent_test

import (
	"context"
	"errors"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/siphon/agent"
	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

const isDarwin = runtime.GOOS == "darwin"

// hopper is an SSH client that records what it was asked to reach.
type hopper struct {
	mu      sync.Mutex
	routes  []engine.SSHRoute
	fars    []engine.Address
	openErr error
	dial    func(ctx context.Context) (net.Conn, error)
	dials   int
	diag    string
	closed  int
}

func (h *hopper) Open(_ context.Context, route engine.SSHRoute, far engine.Address) (engine.Hop, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.routes = append(h.routes, route)
	h.fars = append(h.fars, far)
	if h.openErr != nil {
		return nil, h.openErr
	}
	return &hop{h: h}, nil
}

type hop struct{ h *hopper }

func (p *hop) Dial(ctx context.Context) (net.Conn, error) {
	p.h.mu.Lock()
	p.h.dials++
	dial := p.h.dial
	p.h.mu.Unlock()
	if dial == nil {
		return nil, errors.New("administratively prohibited")
	}
	return dial(ctx)
}

func (p *hop) ToolSocket(string) (string, error) { return "", errors.New("not used by the agent") }

func (p *hop) Diagnostic() string {
	p.h.mu.Lock()
	defer p.h.mu.Unlock()
	return p.h.diag
}

func (p *hop) Close() error {
	p.h.mu.Lock()
	defer p.h.mu.Unlock()
	p.h.closed++
	return nil
}

func (h *hopper) snapshot() (routes []engine.SSHRoute, fars []engine.Address, dials, closed int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]engine.SSHRoute(nil), h.routes...), append([]engine.Address(nil), h.fars...), h.dials, h.closed
}

// An entry bound through an SSH host is reached through the Hopper, at the
// bound address; how the request reaches the SSH host (its key, its
// client) is the request's.
func TestSession_ThroughTheHopper(t *testing.T) {
	t.Parallel()
	addr, conns := holdingServer(t)
	hp := &hopper{dial: func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr.String())
	}}
	h := start(t, agent.Options{Approver: newApprover(true), Hopper: hp})
	h.unlock()

	target := prodTarget
	target.Via.IdentityFile, target.Via.Client = "~/.ssh/other", engine.SSHBuiltin
	s, err := h.session("prod", target, nil)
	require.NoError(t, err)

	routes, fars, _, _ := hp.snapshot()
	require.Equal(t, []engine.SSHRoute{{Host: "bastion", Port: 22, User: "deploy", IdentityFile: "~/.ssh/other", Client: engine.SSHBuiltin}}, routes)
	require.Equal(t, []engine.Address{{Host: "db.internal", Port: 3306}}, fars)

	c, err := net.Dial("unix", s.Socket())
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	select {
	case <-conns:
	case <-time.After(5 * time.Second):
		t.Fatal("the hop was not dialed")
	}

	require.NoError(t, s.Close())
	require.Eventually(t, func() bool {
		_, _, dials, closed := hp.snapshot()
		return dials == 1 && closed == 1
	}, 5*time.Second, 10*time.Millisecond, "the hop is closed with its session")
}

func TestSession_Unreachable(t *testing.T) {
	t.Parallel()
	t.Run("no SSH client", func(t *testing.T) {
		t.Parallel()
		h := start(t, agent.Options{Approver: newApprover(true)})
		h.unlock()
		_, err := h.session("prod", prodTarget, nil)
		require.Equal(t, agent.CodeUnreachable, code(t, err))
		require.ErrorContains(t, err, "no SSH client")
	})
	t.Run("the hop fails", func(t *testing.T) {
		t.Parallel()
		h := start(t, agent.Options{Approver: newApprover(true), Hopper: &hopper{openErr: errors.New("Permission denied (publickey)")}})
		h.unlock()
		_, err := h.session("prod", prodTarget, nil)
		require.Equal(t, agent.CodeUnreachable, code(t, err))
		require.ErrorContains(t, err, "Permission denied (publickey)")
	})
	t.Run("the far end refuses", func(t *testing.T) {
		t.Parallel()
		hp := &hopper{diag: "channel 0: open failed: connect failed: Connection refused"}
		h := start(t, agent.Options{Approver: newApprover(true), Hopper: hp})
		h.unlock()
		s, err := h.session("prod", prodTarget, nil)
		require.NoError(t, err)
		defer func() { _ = s.Close() }()
		c, err := net.Dial("unix", s.Socket())
		require.NoError(t, err)
		_, _ = c.Read(make([]byte, 1)) // closed once the login fails
		_ = c.Close()
		require.Eventually(t, func() bool {
			return contains(h.log.String(), "agent: login failed") && contains(h.log.String(), "Connection refused")
		}, 5*time.Second, 10*time.Millisecond, "the carrier's words are in the log")
	})
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

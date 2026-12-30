//go:build integration

package stacktest

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/login"
)

// Sessions is a connector whose every link is a session already logged in:
// a unix socket of package login's, for one database, that takes any user
// and no password.
type Sessions struct {
	mu    sync.Mutex
	needs []engine.Need
}

// Needs are what the links made so far were for.
func (c *Sessions) Needs() []engine.Need {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]engine.Need(nil), c.needs...)
}

func (c *Sessions) Connect(_ context.Context, target engine.Target, need engine.Need) (engine.Link, error) {
	c.mu.Lock()
	c.needs = append(c.needs, need)
	c.mu.Unlock()
	handshake, err := login.For(target.Kind)
	if err != nil {
		return nil, err
	}
	// A socket's path has to be short.
	dir, err := os.MkdirTemp("/tmp", "session-")
	if err != nil {
		return nil, err
	}
	name := need.ToolSocket
	if name == "" {
		name = "s"
	}
	socket := filepath.Join(dir, name)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	address := net.JoinHostPort(target.Address.Host, strconv.Itoa(target.Address.Port))
	password, _ := target.Credential.(engine.Password)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		login.Serve(ctx, ln, handshake, login.Server{
			Dial: func(ctx context.Context) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", address)
			},
			User: target.User, Password: []byte(password.Value), Database: need.Database,
		}, nil)
	}()
	link := &sessionLink{socket: socket, end: sync.OnceFunc(func() {
		cancel()
		<-done
		_ = os.RemoveAll(dir)
	})}
	if need.Tools {
		link.tools = engine.ToolAccess{Socket: socket, Database: need.Database, Login: link.Login()}
	}
	return link, nil
}

type sessionLink struct {
	socket string
	tools  engine.ToolAccess
	end    func()
}

func (l *sessionLink) Dial(ctx context.Context) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", l.socket)
}
func (l *sessionLink) Login() engine.Login {
	return engine.Login{User: "whoever", Preauthenticated: true}
}
func (l *sessionLink) Tools() engine.ToolAccess { return l.tools }
func (l *sessionLink) Diagnostic() string       { return "" }
func (l *sessionLink) Close() error             { l.end(); return nil }

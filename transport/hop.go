package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"

	"github.com/jlrickert/siphon/engine"
)

// sockets is what both carriers keep of what they handed out: the tool
// sockets they serve and the connections they dialed, so that Close leaves
// nothing behind.
type sockets struct {
	tempDir string

	mu     sync.Mutex
	closed bool
	relays []*relay
	conns  map[net.Conn]struct{}
}

// serve opens a tool socket whose connections dial carries.
func (s *sockets) serve(name string, dial func(ctx context.Context) (net.Conn, error)) (string, error) {
	if !toolSocketSupported {
		return "", errToolSocketUnsupported
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", ErrClosed
	}
	r, err := openRelay(s.tempDir, name, dial)
	if err != nil {
		return "", err
	}
	s.relays = append(s.relays, r)
	return r.socket, nil
}

// track remembers conn until it is closed, and refuses it when the hop
// closed meanwhile.
func (s *sockets) track(conn net.Conn) (net.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = conn.Close()
		return nil, ErrClosed
	}
	if s.conns == nil {
		s.conns = map[net.Conn]struct{}{}
	}
	t := &trackedConn{Conn: conn}
	t.forget = func() {
		s.mu.Lock()
		delete(s.conns, t)
		s.mu.Unlock()
	}
	s.conns[t] = struct{}{}
	return t, nil
}

// close closes every tool socket and connection. It reports whether this
// was the first call.
func (s *sockets) close() (bool, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false, nil
	}
	s.closed = true
	relays, conns := s.relays, s.conns
	s.relays, s.conns = nil, nil
	s.mu.Unlock()

	var errs []error
	for _, r := range relays {
		errs = append(errs, r.Close())
	}
	for conn := range conns {
		_ = conn.Close()
	}
	return true, errors.Join(errs...)
}

func (s *sockets) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// trackedConn forgets itself when it is closed.
type trackedConn struct {
	net.Conn
	once   sync.Once
	forget func()
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.forget)
	return err
}

// CloseWrite passes on that nothing more will be written, and the answer
// can still be read. Both carriers' connections can do that; were one
// handed in that cannot, this fails rather than close it whole, which would
// lose the answer.
func (c *trackedConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return fmt.Errorf("half-closing the connection: %w", errors.ErrUnsupported)
}

// farAddress is far as host:port, bracketed when it is IPv6.
func farAddress(far engine.Address) string {
	return net.JoinHostPort(far.Host, strconv.Itoa(far.Port))
}

// builtinHop is a hop over siphon's own SSH client.
type builtinHop struct {
	client *sshClient
	far    string
	sockets
}

func newBuiltinHop(client *sshClient, far engine.Address, tempDir string) *builtinHop {
	return &builtinHop{client: client, far: farAddress(far), sockets: sockets{tempDir: tempDir}}
}

func (h *builtinHop) Dial(ctx context.Context) (net.Conn, error) {
	if h.isClosed() {
		return nil, ErrClosed
	}
	conn, err := h.client.DialContext(ctx, h.far)
	if err != nil {
		return nil, err
	}
	return h.track(conn)
}

func (h *builtinHop) ToolSocket(name string) (string, error) {
	return h.serve(name, func(ctx context.Context) (net.Conn, error) {
		// The relay only copies, so it takes the channel itself.
		return h.client.dialChannel(ctx, h.far)
	})
}

func (h *builtinHop) Diagnostic() string { return h.client.Diagnostic() }

func (h *builtinHop) Close() error {
	first, err := h.close()
	if !first {
		return nil
	}
	// Closing a connection the keepalive already gave up is no failure.
	_ = h.client.Close()
	if err != nil {
		return fmt.Errorf("closing the ssh hop: %w", err)
	}
	return nil
}

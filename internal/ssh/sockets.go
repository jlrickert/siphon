package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// sockets is what a hop has handed out: the tool sockets it serves and the
// connections it dialed, so that Close leaves nothing behind.
type sockets struct {
	tempDir string

	mu     sync.Mutex
	closed bool
	relays []*relay
	conns  map[net.Conn]struct{}
}

// serve opens a tool socket whose connections dial carries.
func (s *sockets) serve(name string, dial func(ctx context.Context) (net.Conn, error)) (string, error) {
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

// close closes every tool socket and connection.
func (s *sockets) close() error {
	s.mu.Lock()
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
	return errors.Join(errs...)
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

// CloseWrite says that nothing more will be written; the answer can still
// be read.
func (c *trackedConn) CloseWrite() error { return c.Conn.(halfCloser).CloseWrite() }

// halfCloser is a connection that can end one direction alone, as every one
// here can: they are all unix sockets.
type halfCloser interface{ CloseWrite() error }

// relay is a unix socket siphon listens on itself, for the client tools: a
// separate program cannot be handed an SSH channel, only something to
// connect to. Each connection to the socket is carried to the far address
// by dial, a channel of the hop's SSH connection.
type relay struct {
	dir      string
	socket   string
	listener net.Listener
	dial     func(ctx context.Context) (net.Conn, error)

	cancel    context.CancelFunc
	conns     sync.WaitGroup
	closeOnce sync.Once
}

// openRelay starts listening on a socket called name in a new directory
// under root that only the current user can enter.
func openRelay(root, name string, dial func(ctx context.Context) (net.Conn, error)) (*relay, error) {
	if name == "" {
		name = defaultToolSocket
	}
	if err := validSocketName(name); err != nil {
		return nil, err
	}
	dir, err := newSocketDir(root)
	if err != nil {
		return nil, err
	}
	socket, err := socketPath(dir, name, 0)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("listening on the tool socket: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &relay{dir: dir, socket: socket, listener: listener, dial: dial, cancel: cancel}
	r.conns.Add(1)
	go r.accept(ctx)
	return r, nil
}

// Close stops listening, ends the connections in flight and removes the
// socket's directory. It is safe to call more than once.
func (r *relay) Close() error {
	var err error
	r.closeOnce.Do(func() {
		r.cancel()
		_ = r.listener.Close()
		r.conns.Wait()
		err = os.RemoveAll(r.dir)
	})
	return err
}

func (r *relay) accept(ctx context.Context) {
	defer r.conns.Done()
	for {
		local, err := r.listener.Accept()
		if err != nil {
			return
		}
		r.conns.Add(1)
		go func() {
			defer r.conns.Done()
			r.carry(ctx, local)
		}()
	}
}

// carry copies one connection both ways until both sides are done.
func (r *relay) carry(ctx context.Context, local net.Conn) {
	defer func() { _ = local.Close() }()
	remote, err := r.dial(ctx)
	if err != nil {
		// The hop keeps the reason for Diagnostic; the tool only sees its
		// connection dropped.
		return
	}
	defer func() { _ = remote.Close() }()
	stop := context.AfterFunc(ctx, func() {
		_ = local.Close()
		_ = remote.Close()
	})
	defer stop()

	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		// Pass the end of one direction on without ending the other.
		_ = dst.(halfCloser).CloseWrite()
		done <- struct{}{}
	}
	go pipe(remote, local)
	go pipe(local, remote)
	<-done
	<-done
}

// maxSocketPath is the longest unix socket path every supported platform
// accepts (macOS allows 104 bytes including the terminator).
const maxSocketPath = 103

// defaultToolSocket is the file name of a tool socket when the engine does
// not care what it is called.
const defaultToolSocket = "tool.sock"

// newSocketDir makes a new directory only the current user can enter, under
// root, or under /tmp when root is empty.
func newSocketDir(root string) (string, error) {
	if root == "" {
		root = socketBaseDir()
	}
	dir, err := os.MkdirTemp(root, "siphon-")
	if err != nil {
		return "", fmt.Errorf("creating a socket directory: %w", err)
	}
	return dir, nil
}

// socketPath is name in dir, refused when it is not a plain file name or the
// path is too long for a socket. extra is room ssh needs beyond the name
// (it binds to a temporary name first).
func socketPath(dir, name string, extra int) (string, error) {
	if err := validSocketName(name); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if len(path)+extra > maxSocketPath {
		return "", fmt.Errorf("socket path %q is too long (%d bytes, limit %d)", path, len(path)+extra, maxSocketPath)
	}
	return path, nil
}

func validSocketName(name string) error {
	if name == "" || name == "." || name == ".." || name != filepath.Base(name) ||
		strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("invalid socket name %q", name)
	}
	return nil
}

// socketBaseDir prefers /tmp because the default temporary directory on
// macOS is long enough to push a socket path past the platform limit.
func socketBaseDir() string {
	if info, err := os.Stat("/tmp"); err == nil && info.IsDir() {
		return "/tmp"
	}
	return os.TempDir()
}

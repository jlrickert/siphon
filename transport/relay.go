package transport

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
)

// relay is a unix socket siphon listens on itself, for the client tools: a
// separate program cannot be handed an SSH channel, only something to
// connect to. Each connection to the socket is carried to the far address
// by dial, a channel of the hop's SSH connection.
//
// Ported from the reference's runner/relay.go, made independent of the
// carrier: both carriers serve their tool sockets this way.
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
		if half, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		} else {
			_ = dst.Close()
		}
		done <- struct{}{}
	}
	go pipe(remote, local)
	go pipe(local, remote)
	<-done
	<-done
}

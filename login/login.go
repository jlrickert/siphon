// Package login logs in to a database server for a client that holds no
// password.
//
// [Serve] accepts connections on a listener, usually a unix socket in a
// private directory. For each one it dials the server, lets the client
// believe it logged in with whatever it sent, logs in to the server itself
// as the real user with the real password, and then copies bytes both ways.
// The client is never sent the password, nor anything made from it it could
// replay: the challenge it answers is the proxy's own.
//
// Nothing of the proxy's own environment or files changes how it logs in:
// not PostgreSQL's PG* variables nor ~/.pgpass (see [Postgres]).
//
// Only login methods that prove the password without sending it are
// spoken: PostgreSQL's SCRAM, MariaDB's mysql_native_password and ed25519.
// A server that asks for the password in the clear is refused, and the
// client told so.
//
// What a client must know to use such a socket:
//
//   - Any user name will do and no password is asked for; one that is sent
//     is ignored.
//   - The socket offers no TLS: it is local, and what runs between the
//     proxy and the server is the proxy's business. Unless [Server] says
//     otherwise, the proxy speaks TLS to a server that offers it,
//     unverified, and in the clear to one that does not. MariaDB's clients
//     insist on TLS unless told otherwise, so the tools get --skip-ssl
//     (and the Go driver tls=false, its default); PostgreSQL's ask, are
//     told no, and go on, or are given sslmode=disable.
//   - A connection is for the session's database ([Server.Database]); see
//     [Postgres] and [MariaDB] for what each engine does with another.
//
// Things to keep true:
//
//   - What the server refuses with reaches the client as the server said it,
//     code and all. Of any other failure the client is told nothing that names
//     the server or the user; onError is.
//   - A cancel request is a connection of its own, passed on to the server.
//   - pgconn's connection is synced before it is taken over: a background read
//     it left pending would lose the server's next reply.
//   - Compression to a MariaDB server is unpacked and packed on the server's
//     side only, and the server's packets numbered again as the client counts.
package login

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/jlrickert/siphon/engine"
)

// Dialer opens a connection to the database server.
type Dialer func(ctx context.Context) (net.Conn, error)

// Server is the server a proxy logs in to, and as whom. A client never sees
// any of it but the database.
type Server struct {
	Dial     Dialer
	User     string
	Password []byte
	// Database is the database the session is for. Empty is the server
	// itself; for PostgreSQL that is its postgres database.
	Database string
	// TLS, when set, is the TLS the proxy speaks to the server, verified as
	// it says: its ServerName is the name the certificate must have. A
	// server that has no TLS is then refused before anything of the login
	// is sent. Plain is no TLS at all, not even to a server that offers it.
	// With neither, the server gets TLS, unverified, if it offers it.
	TLS   *tls.Config
	Plain bool
	// Compress asks a MariaDB server to compress what goes between it and
	// the proxy, with its protocol's zlib. A server that does not offer it
	// is spoken to without. PostgreSQL's protocol has no such thing.
	Compress bool
}

// ErrNoTLS is a server that offers no TLS to a proxy that requires it.
var ErrNoTLS = errors.New("the server offers no TLS, which is required")

// tls is the TLS to speak to the server, or nil for none, and whether it
// must be spoken.
func (s Server) tls() (config *tls.Config, required bool) {
	switch {
	case s.TLS != nil:
		return s.TLS.Clone(), true
	case s.Plain:
		return nil, false
	}
	return serverTLS(), false
}

// refusal is an error the client may read as it is: it names nothing of the
// server.
type refusal string

func (r refusal) Error() string { return string(r) }

// clientText is what a client is told of an error that is not the server's.
// Others, such as a dialer's, name the server's address or the user, which a
// client is not told; whoever runs the proxy is (Serve's onError).
func clientText(err error) string {
	var r refusal
	switch {
	case errors.As(err, &r):
		return r.Error()
	case errors.Is(err, ErrNoTLS):
		return ErrNoTLS.Error()
	}
	return "the server could not be reached, or did not take the login"
}

// Handshake logs the client in to s, and returns the server's connection
// ready for the client's first command. On an error it has told the client
// what the client may know: the server's own words when the server refused,
// and never its address.
type Handshake func(ctx context.Context, client net.Conn, s Server) (net.Conn, error)

// For returns the handshake of an engine.
func For(kind engine.Kind) (Handshake, error) {
	switch kind {
	case engine.MariaDB:
		return MariaDB, nil
	case engine.PostgreSQL:
		return Postgres, nil
	}
	return nil, fmt.Errorf("siphon cannot log in for a client of %s", kind)
}

// serverTLS is the TLS the proxy speaks to a server that offers it, when it
// was told nothing else. The certificate is not verified, as most servers
// have one of their own making. What TLS gives is that nobody listening on
// the way reads the session or the login.
func serverTLS() *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // unverified on purpose: see the comment above
		MinVersion:         tls.VersionTLS12,
	}
}

// handshakeTime is how long a client has to finish logging in. A client
// that connects and says nothing does not hold a connection for ever.
const handshakeTime = 30 * time.Second

// Serve accepts connections on ln until ctx ends or ln is closed (Accept
// returns net.ErrClosed). Each one is logged in with handshake and then copied
// to its server connection. onError, when set, is told about each connection
// that could not be logged in, whose client was told too, and each that could
// not be accepted: Serve tries again after a pause.
//
// When ctx ends, ln is closed and so is every connection still open, and
// Serve returns once they are gone.
func Serve(ctx context.Context, ln net.Listener, handshake Handshake, s Server, onError func(error)) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		conns = map[net.Conn]struct{}{}
	)
	track := func(c net.Conn) bool {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			return false
		}
		conns[c] = struct{}{}
		return true
	}
	untrack := func(c net.Conn) {
		mu.Lock()
		delete(conns, c)
		mu.Unlock()
		_ = c.Close()
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
		mu.Lock()
		for c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	}()
	defer wg.Wait()

	pause := time.Duration(0)
	for {
		client, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			// It passes, such as being out of file descriptors.
			if onError != nil {
				onError(fmt.Errorf("accepting a connection: %w", err))
			}
			pause = min(max(2*pause, 5*time.Millisecond), time.Second)
			select {
			case <-time.After(pause):
			case <-ctx.Done():
			}
			continue
		}
		pause = 0
		if !track(client) {
			_ = client.Close()
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer untrack(client)
			_ = client.SetDeadline(time.Now().Add(handshakeTime))
			hctx, stop := context.WithTimeout(ctx, handshakeTime)
			server, err := handshake(hctx, client, s)
			stop()
			if err != nil {
				if onError != nil && !errors.Is(err, errHandled) && ctx.Err() == nil {
					onError(err)
				}
				return
			}
			if !track(server) {
				_ = server.Close()
				return
			}
			defer untrack(server)
			_ = client.SetDeadline(time.Time{})
			_ = server.SetDeadline(time.Time{})
			splice(client, server)
		}()
	}
}

// errHandled marks a connection that ended as it should without a session,
// such as a cancel request.
var errHandled = errors.New("handled")

// splice copies both ways until either side ends, then closes both so the
// other copy ends too.
func splice(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(a, b); done <- struct{}{} }()
	go func() { _, _ = io.Copy(b, a); done <- struct{}{} }()
	<-done
	_ = a.Close()
	_ = b.Close()
	<-done
}

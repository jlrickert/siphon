package agent

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/login"
	"github.com/jlrickert/siphon/secret"
)

// session is a socket served for one request: every connection to it is
// dialed to the entry's bound address and logged in with its password.
type session struct {
	info   SessionInfo
	socket string
	// done is closed once the session has ended: its socket and directory
	// removed, its connections closed, its copy of the password cleared.
	done chan struct{}
	// ended is why it ended, read after done.
	ended error
}

// defaultSocketName is the session socket's name when the request names
// none.
const defaultSocketName = "db.sock"

// checkSocketName refuses a socket name that is not one plain file name.
func checkSocketName(name string) error {
	switch {
	case name == "":
		return nil
	case name == "." || name == "..", len(name) > 64, strings.ContainsAny(name, "/\\\x00"):
		return fmt.Errorf("%q cannot name a socket", name)
	}
	return nil
}

// openSession serves a session for p until ctx ends, lost is closed (the
// agent was locked), or the agent stops.
//
// The socket is in a new directory of mode 0700 made with the os package,
// and the server is dialed with net: client programs need a real, short
// path, which is the sanctioned exception to doing I/O through the runtime.
func (a *Agent) openSession(ctx context.Context, p Pending, req SessionRequest, e secret.Entry, lost <-chan struct{}) (*session, error) {
	handshake, err := login.For(e.Bound.Kind)
	if err != nil {
		return nil, fail(CodeBadRequest, "%v", err)
	}
	name := req.ToolSocket
	if name == "" {
		name = defaultSocketName
	}
	dial, closeHop, err := a.dialer(ctx, req, e.Bound)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(a.opts.SessionDir, "siphon-session-")
	if err != nil {
		closeHop()
		return nil, fail(CodeInternal, "making the session's directory: %v", err)
	}
	path := filepath.Join(dir, name)
	ln, err := net.Listen("unix", path)
	if err != nil {
		closeHop()
		_ = os.RemoveAll(dir)
		return nil, fail(CodeInternal, "serving the session: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil && runtime.GOOS != "windows" {
		_ = ln.Close()
		closeHop()
		_ = os.RemoveAll(dir)
		return nil, fail(CodeInternal, "serving the session: %v", err)
	}

	s := &session{
		info: SessionInfo{
			ID: p.ID, Entry: p.Entry, Bound: e.Bound.String(), Database: req.Database,
			Caller: p.Caller, Since: a.clock.Now(),
		},
		socket: path,
		done:   make(chan struct{}),
	}
	sctx, cancel := context.WithCancelCause(ctx)
	go func() {
		select {
		case <-lost:
			cancel(fail(CodeLocked, "the agent was locked"))
		case <-a.stopping:
			cancel(errStopping)
		case <-sctx.Done():
		}
	}()

	password := append([]byte(nil), e.Password...)
	server := login.Server{Dial: dial, User: e.Bound.User, Password: password, Database: req.Database}
	a.mu.Lock()
	a.sessions[s.info.ID] = s
	a.mu.Unlock()

	go func() {
		started := a.clock.Now()
		login.Serve(sctx, ln, handshake, server, func(err error) {
			a.audit.write(Record{At: a.clock.Now(), ID: s.info.ID, Event: eventLoginFailed, Entry: p.Entry,
				Bound: s.info.Bound, Database: req.Database, Caller: p.Caller, Reason: err.Error()})
		})
		clear(password)
		closeHop()
		_ = os.RemoveAll(dir)
		s.ended = context.Cause(sctx)
		cancel(nil)
		a.mu.Lock()
		delete(a.sessions, s.info.ID)
		a.mu.Unlock()
		reason := "the caller closed it"
		if ae, ok := s.ended.(*Error); ok {
			reason = ae.Message
		}
		a.audit.write(Record{At: a.clock.Now(), ID: s.info.ID, Event: eventSessionEnded, Entry: p.Entry,
			Bound: s.info.Bound, Database: req.Database, Caller: p.Caller,
			Reason: reason + " after " + a.clock.Since(started).Round(time.Millisecond).String()})
		close(s.done)
	}()
	return s, nil
}

// dialer returns how a session reaches the entry's bound address: through
// the Hopper when it is bound through an SSH host, else directly. It never
// looks at the request's address, only at how the request reaches the SSH
// host (its identity file and SSH client), which cannot change which host
// that is.
func (a *Agent) dialer(ctx context.Context, req SessionRequest, b secret.Binding) (login.Dialer, func(), error) {
	if !b.SSH.IsZero() {
		if a.opts.Hopper == nil {
			return nil, nil, fail(CodeUnreachable, "%s is bound through the SSH host %s, and this agent has no SSH client", req.Entry, b.SSH)
		}
		route := engine.SSHRoute{
			Host: b.SSH.Host, Port: b.SSH.Port, User: b.SSH.User, ConfigFile: b.SSH.ConfigFile,
			IdentityFile: req.Target.Via.IdentityFile, Client: req.Target.Via.Client,
		}
		hop, err := a.opts.Hopper.Open(ctx, route, b.Address())
		if err != nil {
			return nil, nil, fail(CodeUnreachable, "reaching %s: %v", b, err)
		}
		dial := func(ctx context.Context) (net.Conn, error) {
			c, err := hop.Dial(ctx)
			if err != nil {
				if d := hop.Diagnostic(); d != "" {
					err = fmt.Errorf("%w (the SSH host said: %s)", err, d)
				}
			}
			return c, err
		}
		return dial, func() { _ = hop.Close() }, nil
	}
	network, address := "tcp", net.JoinHostPort(b.Host, strconv.Itoa(b.Port))
	if b.Socket != "" {
		network, address = "unix", b.Socket
	}
	dial := func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{Timeout: 30 * time.Second}).DialContext(ctx, network, address)
	}
	return dial, func() {}, nil
}

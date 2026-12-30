// Package connect has the connector that goes to a target itself: over TCP, a
// unix socket, or an SSH host with the installed ssh program, with the
// password its engine.Target says. The server is dialed with net: the
// exception to the rule that I/O goes through the runtime.
package connect

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/proc"
	"github.com/jlrickert/siphon/internal/ssh"
)

var (
	// ErrNoAddress is returned for a target that says nowhere to connect.
	ErrNoAddress = errors.New("no address to connect to")
	// ErrSSH is returned when the SSH host a target is behind cannot be
	// reached, or did not let the target be reached.
	ErrSSH = errors.New("ssh")
	// ErrPasswordCommand is returned when a password command fails or
	// prints nothing.
	ErrPasswordCommand = errors.New("password command failed")
)

// dialTimeout bounds one connection to a server. A server that is there
// answers long before; one behind a firewall that drops packets never does.
const dialTimeout = 20 * time.Second

// An Option changes how a connector works.
type Option func(*direct)

// Interactive lets ssh ask the person at the terminal, for a passphrase or
// about a host's key. Without it a login that needs an answer fails.
func Interactive(d *direct) { d.ssh.Interactive = true }

// Direct returns the connector.
//
// A password command is run once for the life of the connector: the first
// link that needs it runs it, and the links after it use what it printed.
// Make one connector for each command a person runs, so a program that
// asks for a password, or is charged for, is run once for it.
func Direct(rt *toolkit.Runtime, options ...Option) engine.Connector {
	d := &direct{rt: rt, passwords: map[string]string{}}
	for _, option := range options {
		option(d)
	}
	return d
}

type direct struct {
	rt  *toolkit.Runtime
	ssh ssh.Options

	// mu is held while a password command runs, so two links at once do
	// not run it twice. passwords are what the commands printed, by argv.
	mu        sync.Mutex
	passwords map[string]string
}

// Connect makes a link to t. A password command is run when the first link
// that needs it is made, and never otherwise.
func (d *direct) Connect(ctx context.Context, t engine.Target, need engine.Need) (engine.Link, error) {
	addr := t.Address
	if addr.Path != "" {
		// A file: there is nothing to log in to, and nothing to dial.
		if !t.Via.IsZero() {
			return nil, fmt.Errorf("%s: a file behind an SSH host: %w", t.Label(), engine.ErrUnsupported)
		}
		host, err := d.rt.HostPath(addr.Path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.Label(), err)
		}
		login := engine.Login{User: t.User}
		return &link{
			login: login,
			tools: engine.ToolAccess{Path: host, Database: need.Database, Login: login},
			dial: func(context.Context) (net.Conn, error) {
				return nil, fmt.Errorf("%s is a file, opened where it is: %w", host, engine.ErrUnsupported)
			},
		}, nil
	}
	if addr.Socket == "" && (addr.Host == "" || addr.Port == 0) {
		return nil, fmt.Errorf("%s: %w: it needs a host and port, or a socket", t.Label(), ErrNoAddress)
	}

	password, err := d.password(ctx, t.Credential)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", t.Label(), err)
	}
	login := engine.Login{User: t.User, Password: password}
	l := &link{login: login}
	tools := engine.ToolAccess{Database: need.Database, Login: login}

	switch {
	case !t.Via.IsZero():
		hop, err := ssh.Open(ctx, d.rt, t.Via, addr, d.ssh)
		if err == nil && need.Tools {
			if tools.Socket, err = hop.ToolSocket(need.ToolSocket); err != nil {
				_ = hop.Close()
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.Label(), sshError{err})
		}
		l.hop = hop
		l.dial = func(ctx context.Context) (net.Conn, error) {
			conn, err := hop.Dial(ctx)
			if err != nil {
				return nil, sshError{err}
			}
			return conn, nil
		}
	case addr.Socket != "":
		l.dial = dialer("unix", addr.Socket)
		tools.Socket = addr.Socket
	default:
		l.dial = dialer("tcp", net.JoinHostPort(addr.Host, strconv.Itoa(addr.Port)))
		tools.Host, tools.Port = addr.Host, addr.Port
	}
	if need.Tools {
		l.tools = tools
	}
	return l, nil
}

func dialer(network, address string) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		d := net.Dialer{Timeout: dialTimeout}
		return d.DialContext(ctx, network, address)
	}
}

// password returns the password a credential gives.
func (d *direct) password(ctx context.Context, credential engine.Credential) (string, error) {
	switch c := credential.(type) {
	case nil:
		return "", nil
	case engine.Password:
		return c.Value, nil
	case engine.Command:
		key := strings.Join(c.Argv, "\x00")
		d.mu.Lock()
		defer d.mu.Unlock()
		if password, ok := d.passwords[key]; ok {
			return password, nil
		}
		password, err := d.runPasswordCommand(ctx, c)
		if err != nil {
			// A failure is not kept: the next link runs the command again.
			return "", err
		}
		d.passwords[key] = password
		return password, nil
	}
	return "", fmt.Errorf("unknown kind of credential %T", credential)
}

// runPasswordCommand runs the program, without a shell, and returns the
// first line it prints. What it prints never goes into an error; what it
// writes to its error output does.
func (d *direct) runPasswordCommand(ctx context.Context, c engine.Command) (string, error) {
	if len(c.Argv) == 0 || c.Argv[0] == "" {
		return "", fmt.Errorf("%w: no program given", ErrPasswordCommand)
	}
	path, err := proc.LookPath(d.rt)(c.Argv[0])
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPasswordCommand, err)
	}
	out, err := proc.Output(ctx, d.rt, proc.Command{Path: path, Args: c.Argv[1:]})
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPasswordCommand, err)
	}
	line, _, _ := strings.Cut(out, "\n")
	line = strings.TrimSuffix(line, "\r")
	if line == "" {
		return "", fmt.Errorf("%w: %s printed no password", ErrPasswordCommand, c.Argv[0])
	}
	return line, nil
}

// sshError is an error of the ssh hop's, which says so itself, and is ErrSSH.
type sshError struct{ error }

func (e sshError) Is(target error) bool { return target == ErrSSH }
func (e sshError) Unwrap() error        { return e.error }

// link is a direct link: a dialer, how the tools reach the same place, and
// the hop both go through, if any.
type link struct {
	login engine.Login
	tools engine.ToolAccess
	dial  func(context.Context) (net.Conn, error)
	hop   *ssh.Hop
}

func (l *link) Dial(ctx context.Context) (net.Conn, error) { return l.dial(ctx) }
func (l *link) Login() engine.Login                        { return l.login }
func (l *link) Tools() engine.ToolAccess                   { return l.tools }

func (l *link) Diagnostic() string {
	if l.hop == nil {
		return ""
	}
	return l.hop.Diagnostic()
}

func (l *link) Close() error {
	if l.hop == nil {
		return nil
	}
	return l.hop.Close()
}

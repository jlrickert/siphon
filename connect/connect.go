// Package connect has the connector that goes to a target itself: over TCP or
// a unix socket, with the password its engine.Target says. The server is
// dialed with net: the exception to the rule that I/O goes through the
// runtime.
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
)

var (
	// ErrNoAddress is returned for a target that says nowhere to connect.
	ErrNoAddress = errors.New("no address to connect to")
	// ErrPasswordCommand is returned when a password command fails or
	// prints nothing.
	ErrPasswordCommand = errors.New("password command failed")
)

// dialTimeout bounds one connection to a server. A server that is there
// answers long before; one behind a firewall that drops packets never does.
const dialTimeout = 20 * time.Second

// Direct returns the connector.
//
// A password command is run once for the life of the connector: the first
// link that needs it runs it, and the links after it use what it printed.
// Make one connector for each command a person runs, so a program that
// asks for a password, or is charged for, is run once for it.
func Direct(rt *toolkit.Runtime) engine.Connector {
	return &direct{rt: rt, passwords: map[string]string{}}
}

type direct struct {
	rt *toolkit.Runtime

	// mu is held while a password command runs, so two links at once do
	// not run it twice. passwords are what the commands printed, by argv.
	mu        sync.Mutex
	passwords map[string]string
}

// Connect makes a link to t. A password command is run when the first link
// that needs it is made, and never otherwise.
func (d *direct) Connect(ctx context.Context, t engine.Target, need engine.Need) (engine.Link, error) {
	addr := t.Address
	if !t.Via.IsZero() {
		return nil, fmt.Errorf("%s: through an SSH host: %w", t.Label(), engine.ErrUnsupported)
	}
	if addr.Path != "" {
		// A file: there is nothing to log in to, and nothing to dial.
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

// link is a direct link: a dialer, and how the tools reach the same place.
type link struct {
	login engine.Login
	tools engine.ToolAccess
	dial  func(context.Context) (net.Conn, error)
}

func (l *link) Dial(ctx context.Context) (net.Conn, error) { return l.dial(ctx) }
func (l *link) Login() engine.Login                        { return l.login }
func (l *link) Tools() engine.ToolAccess                   { return l.tools }
func (l *link) Diagnostic() string                         { return "" }
func (l *link) Close() error                               { return nil }

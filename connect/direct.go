// Package connect holds the direct connector: the one that logs in itself,
// with a password from configuration, the environment or a program.
//
// A password in the vault (engine.Secret) never comes here: the agent's
// connector asks the agent for a session that is already logged in.
package connect

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/proc"
)

var (
	// ErrNeedsAgent is returned for a target whose password is in the
	// vault: only the agent's connector reaches it.
	ErrNeedsAgent = errors.New("the password is in the vault, and only the agent can log in with it")
	// ErrNoAddress is returned for a target that says nowhere to connect.
	ErrNoAddress = errors.New("no address to connect to")
	// ErrNoHopper is returned for a target behind an SSH host when the
	// connector was made without a way to reach one.
	ErrNoHopper = errors.New("no SSH transport to reach it through")
	// ErrNotNetwork is returned for a file reached through an SSH host.
	ErrNotNetwork = errors.New("a database file cannot be reached through an SSH host")
	// ErrPasswordCommand is returned when a password command fails or
	// prints nothing.
	ErrPasswordCommand = errors.New("password command failed")
)

// Direct returns the connector that logs in itself. hopper carries the
// targets that are behind an SSH host; it may be nil when none are.
//
// A password command is run once for the life of the connector: the first
// link that needs it runs it, and the links after it use what it printed.
// Make one connector for each command a person runs, so a program that
// asks for a password, or is charged for, is run once for it.
func Direct(rt *toolkit.Runtime, hopper engine.Hopper) engine.Connector {
	return &direct{rt: rt, hopper: hopper, passwords: map[string]string{}}
}

type direct struct {
	rt     *toolkit.Runtime
	hopper engine.Hopper

	// mu is held while a password command runs, so two links at once do
	// not run it twice. passwords are what the commands printed, by argv.
	mu        sync.Mutex
	passwords map[string]string
}

// Connect makes a link to t. A password command is run when the first link
// that needs it is made, and never otherwise.
func (d *direct) Connect(ctx context.Context, t engine.Target, need engine.Need) (engine.Link, error) {
	if _, ok := t.Credential.(engine.Secret); ok {
		return nil, fmt.Errorf("%s: %w; connect through the agent's connector", t.Label(), ErrNeedsAgent)
	}
	addr := t.Address
	if addr.Path != "" {
		// A file: there is nothing to log in to, and nothing to dial.
		if !t.Via.IsZero() {
			return nil, fmt.Errorf("%s: %w", t.Label(), ErrNotNetwork)
		}
		host, err := d.rt.HostPath(addr.Path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.Label(), err)
		}
		login := engine.Login{User: t.User}
		return &link{
			login: login,
			tools: engine.ToolAccess{Path: host, Database: need.Database, Login: login, Tools: t.Tools},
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
	tools := engine.ToolAccess{Database: need.Database, Login: login, Tools: t.Tools}

	switch {
	case !t.Via.IsZero():
		if d.hopper == nil {
			return nil, fmt.Errorf("%s: %w", t.Label(), ErrNoHopper)
		}
		hop, err := d.hopper.Open(ctx, t.Via, addr)
		if err != nil {
			return nil, fmt.Errorf("%s: through %s: %w", t.Label(), t.Via.Host, err)
		}
		l.dial, l.diagnostic, l.close = hop.Dial, hop.Diagnostic, hop.Close
		if need.Tools {
			socket, err := hop.ToolSocket(need.ToolSocket)
			if err != nil {
				_ = hop.Close()
				return nil, fmt.Errorf("%s: through %s: %w", t.Label(), t.Via.Host, err)
			}
			tools.Socket = socket
		}
	case addr.Socket != "":
		socket := addr.Socket
		l.dial = func(ctx context.Context) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socket)
		}
		tools.Socket = socket
	default:
		address := net.JoinHostPort(addr.Host, strconv.Itoa(addr.Port))
		l.dial = func(ctx context.Context) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "tcp", address)
		}
		tools.Host, tools.Port = addr.Host, addr.Port
	}
	if need.Tools {
		l.tools = tools
	}
	return l, nil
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
	path, err := proc.Find(c.Argv[0], nil, nil, nil)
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
	login      engine.Login
	tools      engine.ToolAccess
	dial       func(context.Context) (net.Conn, error)
	diagnostic func() string
	close      func() error

	once     sync.Once
	closeErr error
}

func (l *link) Dial(ctx context.Context) (net.Conn, error) { return l.dial(ctx) }
func (l *link) Login() engine.Login                        { return l.login }
func (l *link) Tools() engine.ToolAccess                   { return l.tools }

func (l *link) Diagnostic() string {
	if l.diagnostic == nil {
		return ""
	}
	return l.diagnostic()
}

func (l *link) Close() error {
	l.once.Do(func() {
		if l.close != nil {
			l.closeErr = l.close()
		}
	})
	return l.closeErr
}

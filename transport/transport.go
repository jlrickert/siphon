// Package transport carries connections through SSH hosts: it is siphon's
// engine.Hopper.
//
// Two carriers give the same engine.Hop:
//
//   - The installed ssh program, the default, so that everything in the
//     user's ssh configuration works. Open starts a master connection
//     (ssh -N -M -S <private dir>/ctl -- host) and waits for its control
//     socket; each Dial asks that master, over its control socket, for a
//     stdio forward to the far address, handing it one end of a socket pair
//     (the protocol ssh -W speaks to a master). The other end is the
//     connection: a real socket, with deadlines, and no program per
//     connection.
//   - Siphon's own client (golang.org/x/crypto/ssh), when there is no ssh
//     program or the route asks for it. Each Dial is a direct-tcpip channel.
//
// A tool socket (Hop.ToolSocket) is served by siphon on a unix socket in a
// new private directory, whichever the carrier; each connection to it is
// carried like one from Dial. No TCP port is ever opened locally.
package transport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
)

var (
	// ErrNeedsSSHProgram is returned by siphon's own client for a host whose
	// ssh configuration asks for something it does not do. The ssh program
	// does, and is used for it unless the route asks for the builtin
	// client or there is no program.
	ErrNeedsSSHProgram = errors.New("needs the ssh program")
	// ErrNoSSHProgram is returned when the ssh program is needed and none is
	// installed.
	ErrNoSSHProgram = errors.New("no ssh program is installed")
	// ErrSSHLogin is returned when siphon's own client has no key the host
	// accepts.
	ErrSSHLogin = errors.New("ssh login failed")
	// ErrHostKey is returned by siphon's own client when the host's key is
	// unknown or has changed. Nothing is ever added to known_hosts.
	ErrHostKey = errors.New("host key not trusted")
	// ErrRefused is returned when the SSH host refuses to open the far
	// address. The message is the host's.
	ErrRefused = errors.New("refused by the ssh host")
	// ErrClosed is returned by a hop that was closed, or whose SSH
	// connection has ended.
	ErrClosed = errors.New("the ssh connection is closed")
)

// Options are how hops are opened.
type Options struct {
	// Interactive: a person is at a terminal. Only then may ssh prompt (the
	// program runs without BatchMode) and Passphrase be asked.
	Interactive bool
	// Passphrase asks for the passphrase of an encrypted key file, for
	// siphon's own client. The ssh program asks for itself.
	Passphrase func(file string) (string, error)
	// Program is the ssh program to run. Empty finds ssh on the runtime's
	// PATH.
	Program string
	// TempDir is where the private directories for sockets are made. Empty
	// is /tmp, which keeps socket paths short.
	TempDir string
}

// New returns the Hopper that opens hops with rt and opts.
func New(rt *toolkit.Runtime, opts Options) engine.Hopper {
	return &hopper{rt: rt, opts: opts}
}

type hopper struct {
	rt   *toolkit.Runtime
	opts Options
}

// Open reaches far through route: with the ssh program unless the route
// says builtin, or says auto and there is no ssh program.
func (h *hopper) Open(ctx context.Context, route engine.SSHRoute, far engine.Address) (engine.Hop, error) {
	hop, err := h.open(ctx, route, far)
	if err != nil {
		return nil, fmt.Errorf("ssh %s: %w", route.Host, err)
	}
	return hop, nil
}

func (h *hopper) open(ctx context.Context, route engine.SSHRoute, far engine.Address) (engine.Hop, error) {
	if err := validateRoute(route); err != nil {
		return nil, err
	}
	if err := validateFar(far); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	choice := route.Client
	if choice == "" {
		choice = engine.SSHAuto
	}
	switch choice {
	case engine.SSHProgram:
		program, err := h.program()
		if err != nil {
			return nil, err
		}
		return openProgram(ctx, h.rt, h.opts, program, route, far)
	case engine.SSHBuiltin:
		return h.openBuiltin(ctx, route, far)
	case engine.SSHAuto:
		program, err := h.program()
		if err == nil && programSupported {
			h.rt.Logger().Debug("ssh hop", "host", route.Host, "carrier", "program", "program", program)
			return openProgram(ctx, h.rt, h.opts, program, route, far)
		}
		h.rt.Logger().Debug("ssh hop", "host", route.Host, "carrier", "builtin")
		hop, err := h.openBuiltin(ctx, route, far)
		if errors.Is(err, ErrNeedsSSHProgram) {
			return nil, fmt.Errorf("%w, and %w", err, ErrNoSSHProgram)
		}
		return hop, err
	}
	return nil, fmt.Errorf("unknown ssh client %q (%s, %s or %s)", choice, engine.SSHAuto, engine.SSHProgram, engine.SSHBuiltin)
}

// program finds the ssh program.
func (h *hopper) program() (string, error) {
	if !programSupported {
		return "", fmt.Errorf("%w: the ssh program is not supported on this platform", ErrNoSSHProgram)
	}
	name := h.opts.Program
	if name == "" {
		name = "ssh"
	}
	path, err := lookPath(h.rt, name)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoSSHProgram, err)
	}
	return path, nil
}

// lookPath finds an executable as a shell would, on the runtime's PATH. The
// program is a host path, run as one, like every client tool.
func lookPath(rt *toolkit.Runtime, name string) (string, error) {
	if strings.ContainsRune(name, filepath.Separator) {
		if executable(name) {
			return name, nil
		}
		return "", fmt.Errorf("%s is not an executable", name)
	}
	for _, dir := range filepath.SplitList(rt.Get("PATH")) {
		if dir == "" {
			continue
		}
		path := filepath.Join(dir, name)
		if executable(path) {
			return path, nil
		}
	}
	return "", fmt.Errorf("%s was not found on the PATH", name)
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func (h *hopper) openBuiltin(ctx context.Context, route engine.SSHRoute, far engine.Address) (engine.Hop, error) {
	settings, err := ResolveSSH(h.rt, route)
	if err != nil {
		return nil, err
	}
	opts := sshOptions{}
	if h.opts.Interactive {
		opts.Passphrase = h.opts.Passphrase
	}
	client, err := dialSSH(ctx, h.rt, settings, opts)
	if err != nil {
		return nil, err
	}
	return newBuiltinHop(client, far, h.opts.TempDir), nil
}

// validateRoute refuses a host or user that the ssh program would read as an
// option. Both carriers apply it, so a route is as valid for one as for the
// other.
func validateRoute(route engine.SSHRoute) error {
	switch {
	case route.Host == "":
		return errors.New("an ssh host is required")
	case strings.HasPrefix(route.Host, "-"):
		return fmt.Errorf("invalid ssh host %q", route.Host)
	case strings.HasPrefix(route.User, "-"):
		return fmt.Errorf("invalid ssh user %q", route.User)
	case strings.ContainsAny(route.Host+route.User, " \t\r\n\x00"):
		return fmt.Errorf("invalid ssh host %q or user %q", route.Host, route.User)
	case route.Port < 0 || route.Port > 65535:
		return fmt.Errorf("invalid ssh port %d", route.Port)
	}
	return nil
}

// validateFar refuses what a hop cannot reach: it carries to a host and
// port as the SSH host sees them.
func validateFar(far engine.Address) error {
	switch {
	case far.Socket != "" || far.Path != "":
		return fmt.Errorf("%s: an ssh hop reaches a host and port, not a socket or a file", far)
	case far.Host == "":
		return errors.New("the address beyond the ssh host needs a host")
	case far.Port <= 0 || far.Port > 65535:
		return fmt.Errorf("invalid port %d beyond the ssh host", far.Port)
	case strings.ContainsAny(far.Host, " \t\r\n\x00"):
		return fmt.Errorf("invalid host %q beyond the ssh host", far.Host)
	}
	return nil
}

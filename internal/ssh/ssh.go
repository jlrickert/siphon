// Package ssh reaches a database behind an SSH host with the installed ssh
// program, so that everything in the user's ssh configuration works.
//
// [Open] starts one master connection for a hop and waits until it is logged
// in. Each [Hop.Dial] asks that master, over its control socket, for a forward
// to the far address (what ssh -W asks), and hands it one end of a socket pair.
// The other end is the connection: a real socket, with deadlines, and no
// program for each connection. A client tool gets a unix socket that siphon
// serves ([Hop.ToolSocket]), each connection to it carried the same way.
//
// Things to keep true:
//
//   - No TCP port is ever opened locally, and the far host is never looked up
//     here: it is a name on the SSH host.
//   - Nothing weakens the host key check: what the user's configuration says
//     about it stands. The host always comes after "--", and a host or user
//     that starts with "-" is refused, so neither is read as an option.
//   - The master is in a process group of its own, so a Ctrl-C at the terminal
//     leaves it up for siphon to clean up through; only Close ends it, with a
//     proxy command that outlives it. To let it ask a person for a passphrase
//     it is lent the terminal, until it is logged in ([lendTerminal]). With
//     nobody there it never asks (BatchMode).
//   - The master's end of a socket pair is closed here only once the master has
//     answered: a socket whose last descriptor is on its way can be reclaimed
//     by the kernel (macOS does), and the master then reads an end nobody sent.
//   - What the SSH host refuses is an error of Dial itself, in the host's own
//     words, which the master prints and which may lag its answer.
//   - A connection that is done sending can still read its answer
//     (CloseWrite), through Dial and a tool socket alike.
//   - Sockets are in new directories of the user's alone under /tmp, as ssh and
//     the client tools need short paths of the host's: an exception to the rule
//     that files go through the runtime. Close leaves none of them, nor a
//     program.
package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/proc"
)

var (
	// ErrNoProgram is returned when no ssh program is installed.
	ErrNoProgram = errors.New("no ssh program is installed")
	// ErrLogin is returned when ssh did not connect or log in to the host.
	ErrLogin = errors.New("ssh did not connect")
	// ErrRefused is returned when the SSH host refuses to open the far
	// address. The message is the host's.
	ErrRefused = errors.New("refused by the ssh host")
	// ErrClosed is returned by a hop that was closed, or whose SSH
	// connection has ended.
	ErrClosed = errors.New("the ssh connection is closed")
)

const (
	// readyTimeout bounds the wait for the master to log in when nobody can
	// be asked anything. With a person at the terminal only the context
	// bounds it: they may be typing a passphrase.
	readyTimeout = 30 * time.Second
	// reportWait bounds the wait for the master's own account of a forward
	// the host refused.
	reportWait = 2 * time.Second
	// dialTimeout bounds the wait for the SSH host to open a connection.
	dialTimeout = 20 * time.Second
	// endWait bounds the wait for a master that was asked to exit.
	endWait = 3 * time.Second
)

// Options are how hops are opened.
type Options struct {
	// Interactive: a person is at the terminal, and ssh may ask them.
	Interactive bool
	// Program is the ssh program. Empty finds ssh on the runtime's PATH.
	Program string
	// TempDir is where directories for sockets are made. Empty is /tmp,
	// which keeps their paths short.
	TempDir string
}

// Hop is a way to one address as an SSH host sees it.
type Hop struct {
	far     engine.Address
	dir     string
	ctl     string
	cmd     *exec.Cmd
	stderr  *watchedBuffer
	exited  chan struct{}
	stop    context.CancelFunc
	sockets sockets

	mu      sync.Mutex
	refusal string // of the last connection asked for, if it was refused

	close func() error
}

// Open logs in to route's host with the ssh program and returns the way to
// far through it.
func Open(ctx context.Context, rt *toolkit.Runtime, route engine.SSHRoute, far engine.Address, opts Options) (*Hop, error) {
	hop, err := open(ctx, rt, route, far, opts)
	if err != nil {
		return nil, fmt.Errorf("ssh %s: %w", route.Host, err)
	}
	return hop, nil
}

func open(ctx context.Context, rt *toolkit.Runtime, route engine.SSHRoute, far engine.Address, opts Options) (*Hop, error) {
	if err := errors.Join(checkRoute(route), checkFar(far), ctx.Err()); err != nil {
		return nil, err
	}
	program := opts.Program
	if program == "" {
		program = "ssh"
	}
	program, err := proc.LookPath(rt)(program)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoProgram, err)
	}
	// Paths in the route are the runtime's; ssh is given the host's.
	for _, path := range []*string{&route.ConfigFile, &route.IdentityFile} {
		if *path != "" {
			if *path, err = rt.HostPath(*path); err != nil {
				return nil, err
			}
		}
	}
	hop, err := start(ctx, rt, program, masterArgs(route, !opts.Interactive, noFork...), far, opts)
	if errors.Is(err, ErrLogin) && strings.Contains(strings.ToLower(err.Error()), unknownOption) {
		// An ssh older than the option, whose configuration cannot have it.
		return start(ctx, rt, program, masterArgs(route, !opts.Interactive), far, opts)
	}
	return hop, err
}

// noFork keeps the master in the foreground, whatever the configuration says: in
// the background nothing here could end it. unknownOption is how an ssh before
// 8.7 answers it.
var noFork = []string{"-o", "ForkAfterAuthentication=no"}

const unknownOption = "bad configuration option: forkafterauthentication"

// ctlName is the master's control socket. ssh binds another name first (the
// path, a dot and 16 characters) and renames it into place, so the socket
// appears only once the master is logged in.
const (
	ctlName  = "ctl"
	ctlExtra = 17
)

// start runs the master with args and a control socket in a new directory, and
// waits until it is logged in.
func start(ctx context.Context, rt *toolkit.Runtime, program string, args []string, far engine.Address, opts Options) (_ *Hop, err error) {
	dir, err := newSocketDir(opts.TempDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	ctl, err := socketPath(dir, ctlName, ctlExtra)
	if err != nil {
		return nil, err
	}
	// The master outlives ctx; Close ends it.
	life, stop := context.WithCancel(context.WithoutCancel(ctx))
	cmd := exec.CommandContext(life, program, append([]string{"-S", ctl}, args...)...)
	cmd.Env = rt.Environ()
	h := &Hop{far: far, dir: dir, ctl: ctl, cmd: cmd, stderr: newWatchedBuffer(), exited: make(chan struct{}), stop: stop}
	h.sockets.tempDir = opts.TempDir
	h.close = sync.OnceValue(h.end)
	cmd.Stderr = h.stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Ask ssh to exit rather than kill it, so it takes its control socket
	// with it; it is killed if it does not. A proxy command is in its group,
	// and may not notice that ssh has gone.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = endWait

	run, takeBack := cmd.Start, func() {}
	if opts.Interactive {
		run, takeBack = lendTerminal(cmd)
	}
	defer takeBack()
	if err := run(); err != nil {
		stop()
		return nil, fmt.Errorf("starting %s: %w", program, err)
	}
	go func() {
		// Wait returns once ssh has exited and its error output is read to
		// the end, so a failure's account is whole by then.
		_ = cmd.Wait()
		close(h.exited)
	}()
	if err := h.waitReady(ctx, !opts.Interactive); err != nil {
		_ = h.Close()
		return nil, err
	}
	return h, nil
}

// masterArgs is the master's command line, less its control socket, with
// options before those of the route.
func masterArgs(route engine.SSHRoute, batch bool, options ...string) []string {
	args := append([]string{
		"-N", "-M",
		// In the foreground, with no forwards of the configuration's
		// (which could listen on a port here), and checked now and then.
		"-o", "ControlPersist=no",
		"-o", "ClearAllForwardings=yes",
		"-o", "ServerAliveInterval=30",
	}, options...)
	if batch {
		args = append(args, "-o", "BatchMode=yes")
	}
	if route.ConfigFile != "" {
		args = append(args, "-F", route.ConfigFile)
	}
	if route.IdentityFile != "" {
		args = append(args, "-i", route.IdentityFile, "-o", "IdentitiesOnly=yes")
	}
	if route.Port != 0 {
		args = append(args, "-p", strconv.Itoa(route.Port))
	}
	if route.User != "" {
		args = append(args, "-l", route.User)
	}
	return append(args, "--", route.Host)
}

// waitReady blocks until the master's control socket exists, or reports why
// it does not.
func (h *Hop) waitReady(ctx context.Context, bounded bool) error {
	var deadline <-chan time.Time
	if bounded {
		timer := time.NewTimer(readyTimeout)
		defer timer.Stop()
		deadline = timer.C
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if info, err := os.Stat(h.ctl); err == nil && info.Mode()&os.ModeSocket != 0 {
			return nil
		}
		select {
		case <-h.exited:
			return h.failure(ErrLogin)
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return h.failure(fmt.Errorf("%w in %s", ErrLogin, readyTimeout))
		case <-tick.C:
		}
	}
}

// failure is err with what ssh printed, if it printed anything.
func (h *Hop) failure(err error) error {
	if report := cleanOutput(h.stderr.String()); report != "" {
		return fmt.Errorf("%w: %s", err, report)
	}
	return err
}

// Dial opens a connection to the far address.
func (h *Hop) Dial(ctx context.Context) (net.Conn, error) {
	conn, err := h.dial(ctx)
	if err != nil {
		return nil, err
	}
	return h.sockets.track(conn)
}

func (h *Hop) dial(ctx context.Context) (net.Conn, error) {
	if h.sockets.isClosed() {
		return nil, ErrClosed
	}
	before := strings.Count(h.stderr.String(), openFailed)
	bounded, done := context.WithTimeout(ctx, dialTimeout)
	conn, err := muxStdioForward(bounded, h.ctl, h.far.Host, h.far.Port)
	timedOut := bounded.Err() != nil
	done()
	var refused *muxRefusal
	if errors.As(err, &refused) {
		message := fmt.Sprintf("the ssh host refused to open %s: %s", h.far, h.reason(before, refused.reason))
		h.setRefusal(message)
		return nil, fmt.Errorf("%w: %s", ErrRefused, message)
	}
	h.setRefusal("")
	if err == nil {
		return conn, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	select {
	case <-h.exited:
		return nil, h.failure(ErrClosed)
	default:
		if timedOut {
			err = fmt.Errorf("the ssh host did not answer in %s: %w", dialTimeout, err)
		}
		return nil, fmt.Errorf("opening %s: %w", h.far, err)
	}
}

// reason is why the host refused a forward: what the master prints of it
// beyond the refusals it had printed before, or else what it answered.
func (h *Hop) reason(before int, answered string) string {
	line, ok := h.stderr.waitFor(reportWait, func(s string) (string, bool) {
		return lastOpenFailure(s), strings.Count(s, openFailed) > before
	})
	if ok && line != "" {
		return line
	}
	return answered
}

func (h *Hop) setRefusal(message string) {
	h.mu.Lock()
	h.refusal = message
	h.mu.Unlock()
}

// ToolSocket serves a unix socket called name, or by any name when it is
// empty, whose every connection is one to the far address, and returns its
// path.
func (h *Hop) ToolSocket(name string) (string, error) { return h.sockets.serve(name, h.dial) }

// Diagnostic is why the SSH host refused the last connection, if it did, or
// what else ssh has printed: a tool on a socket only sees its connection
// dropped.
func (h *Hop) Diagnostic() string {
	h.mu.Lock()
	refusal := h.refusal
	h.mu.Unlock()
	if refusal != "" {
		return refusal
	}
	// Refusals that are over explain nothing that fails now.
	return cleanOutput(h.stderr.String(), openFailed)
}

// Close ends the tool sockets and connections, then the master, and leaves
// nothing behind. It may be called more than once.
func (h *Hop) Close() error { return h.close() }

func (h *Hop) end() error {
	err := h.sockets.close()
	h.stop()
	select {
	case <-h.exited:
	case <-time.After(endWait + 2*time.Second):
		_ = h.cmd.Process.Kill()
		<-h.exited
	}
	endGroup(h.cmd.Process.Pid)
	return errors.Join(err, os.RemoveAll(h.dir))
}

// endGroup ends what a master that has exited left in its process group: a proxy
// command that did not notice.
func endGroup(group int) {
	for deadline := time.Now().Add(endWait); syscall.Kill(-group, syscall.SIGTERM) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(-group, syscall.SIGKILL)
			return
		}
	}
}

// checkRoute refuses a host or user that ssh would read as an option.
func checkRoute(route engine.SSHRoute) error {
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

// checkFar refuses what a hop cannot reach.
func checkFar(far engine.Address) error {
	switch {
	case far.Socket != "" || far.Path != "":
		return fmt.Errorf("%s: an ssh host reaches a host and port, not a socket or a file", far)
	case far.Host == "":
		return errors.New("the address beyond the ssh host needs a host")
	case far.Port <= 0 || far.Port > 65535:
		return fmt.Errorf("invalid port %d beyond the ssh host", far.Port)
	case strings.ContainsAny(far.Host, " \t\r\n\x00"):
		return fmt.Errorf("invalid host %q beyond the ssh host", far.Host)
	}
	return nil
}

// openFailed is in the line ssh prints for a channel the host refused:
// "channel 2: open failed: administratively prohibited: open failed".
const openFailed = "open failed: "

// lastOpenFailure is the host's reason in the last such line.
func lastOpenFailure(output string) string {
	reason := ""
	for line := range strings.Lines(output) {
		if _, said, ok := strings.Cut(line, openFailed); ok {
			reason = strings.TrimSpace(said)
		}
	}
	return reason
}

// cleanOutput drops the lines that say nothing about what went wrong, and
// those that hold any of drop, and joins the rest.
func cleanOutput(output string, drop ...string) string {
	drop = append(drop, "setsockopt TCP_NODELAY")
	var kept []string
lines:
	for line := range strings.Lines(output) {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		for _, text := range drop {
			if strings.Contains(line, text) {
				continue lines
			}
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "; ")
}

// watchedBuffer is a buffer that is written and read at once, and that can
// be waited on to change.
type watchedBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	changed chan struct{}
}

func newWatchedBuffer() *watchedBuffer { return &watchedBuffer{changed: make(chan struct{})} }

func (b *watchedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	close(b.changed)
	b.changed = make(chan struct{})
	return n, err
}

func (b *watchedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitFor waits up to timeout for the content to satisfy check, and returns
// what check made of it.
func (b *watchedBuffer) waitFor(timeout time.Duration, check func(string) (string, bool)) (string, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		b.mu.Lock()
		content, changed := b.buf.String(), b.changed
		b.mu.Unlock()
		if result, ok := check(content); ok {
			return result, true
		}
		select {
		case <-changed:
		case <-timer.C:
			return "", false
		}
	}
}

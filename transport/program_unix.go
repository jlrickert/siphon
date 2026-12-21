//go:build unix

package transport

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
)

const (
	programSupported    = true
	toolSocketSupported = true
)

var errToolSocketUnsupported = errors.New("tool sockets are not supported on this platform")

// readyTimeout bounds the wait for the master connection when nobody can be
// prompted. With a person at the terminal only the context bounds it: they
// may be typing a passphrase.
const readyTimeout = 30 * time.Second

// reportWait bounds the wait for the master's own account of a forward the
// SSH host refused. The master writes it before it answers, but its error
// output reaches siphon through a pipe and may lag the answer.
const reportWait = 2 * time.Second

// ctlName is the master's control socket. ssh binds a temporary name (the
// path, a dot and 16 characters) first and renames it into place, so the
// socket appears only once the master is logged in.
const (
	ctlName  = "ctl"
	ctlExtra = 17
)

// programHop is a hop over a master connection of the ssh program.
type programHop struct {
	far     engine.Address
	host    string
	dir     string
	ctl     string
	cmd     *exec.Cmd
	stderr  *watchedBuffer
	exited  chan struct{}
	stopAll context.CancelFunc

	mu      sync.Mutex
	refusal string

	sockets
	closeOnce sync.Once
	closeErr  error
}

// openProgram starts the master connection and waits until its control
// socket is up.
func openProgram(ctx context.Context, rt *toolkit.Runtime, opts Options, program string, route engine.SSHRoute, far engine.Address) (engine.Hop, error) {
	// Paths in the route are the runtime's; ssh is given host paths.
	for _, path := range []*string{&route.ConfigFile, &route.IdentityFile} {
		if *path == "" {
			continue
		}
		host, err := rt.HostPath(*path)
		if err != nil {
			return nil, err
		}
		*path = host
	}

	dir, err := newSocketDir(opts.TempDir)
	if err != nil {
		return nil, err
	}
	ctl, err := socketPath(dir, ctlName, ctlExtra)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}

	// The master outlives Open's context; Close ends it.
	life, stopAll := context.WithCancel(context.WithoutCancel(ctx))
	cmd := exec.CommandContext(life, program, masterArgs(route, ctl, !opts.Interactive)...)
	cmd.Env = rt.Environ()
	cmd.Stdin = nil
	cmd.Stdout = nil
	stderr := newWatchedBuffer()
	cmd.Stderr = stderr
	cmd.SysProcAttr = masterProcAttr(opts.Interactive)
	// Ask ssh to exit instead of killing it outright, so it can take its
	// control socket and any proxy command with it; it is killed if it
	// does not.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second

	if err := cmd.Start(); err != nil {
		stopAll()
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("starting %s: %w", program, err)
	}
	h := &programHop{
		far: far, host: route.Host, dir: dir, ctl: ctl, cmd: cmd,
		stderr: stderr, exited: make(chan struct{}), stopAll: stopAll,
		sockets: sockets{tempDir: opts.TempDir},
	}
	go func() {
		// Wait returns once ssh has exited and its error output is read
		// to the end, so a failure's account is whole by then.
		_ = cmd.Wait()
		close(h.exited)
	}()

	timeout := time.Duration(0)
	if !opts.Interactive {
		timeout = readyTimeout
	}
	if err := h.waitReady(ctx, timeout); err != nil {
		_ = h.Close()
		return nil, err
	}
	return h, nil
}

// masterProcAttr puts the master in a process group of its own when nobody
// is at the terminal. A Ctrl-C (or Ctrl-Z, Ctrl-\) reaches every process
// in the terminal's foreground group, and ssh -N quits on it: the hop would
// be gone before siphon's own handling of the interrupt could use it, to
// cancel what runs and clean up behind it. In its own group only Close ends
// it, as with siphon's own client. With a person at the terminal it stays
// in siphon's group, where it may read the terminal to prompt: a process in
// a background group that reads the terminal is stopped.
func masterProcAttr(interactive bool) *syscall.SysProcAttr {
	if interactive {
		return nil
	}
	return &syscall.SysProcAttr{Setpgid: true}
}

// masterArgs is the master's command line. The host always comes after
// "--", so it is never read as an option, and nothing here weakens host key
// checking: what the user's ssh configuration says about it stands.
func masterArgs(route engine.SSHRoute, ctl string, batch bool) []string {
	args := []string{
		"-N", "-M", "-S", ctl,
		// In the foreground, with no forwards of the configuration's
		// (which could listen on a port here), and checked now and then.
		"-o", "ControlPersist=no",
		"-o", "ClearAllForwardings=yes",
		"-o", "ServerAliveInterval=30",
	}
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

// waitReady blocks until the master's control socket exists, or reports
// why it does not.
func (h *programHop) waitReady(ctx context.Context, timeout time.Duration) error {
	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if info, err := os.Stat(h.ctl); err == nil && info.Mode()&os.ModeSocket != 0 {
			return nil
		}
		select {
		case <-h.exited:
			return h.failure("ssh exited before the connection was up")
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return h.failure(fmt.Sprintf("ssh had not connected after %s", timeout))
		case <-tick.C:
		}
	}
}

func (h *programHop) failure(what string) error {
	if report := cleanSSHOutput(h.stderr.String()); report != "" {
		return fmt.Errorf("%s: %s", what, report)
	}
	return errors.New(what)
}

// Dial asks the master for a stdio forward to the far address.
func (h *programHop) Dial(ctx context.Context) (net.Conn, error) {
	conn, err := h.dial(ctx)
	if err != nil {
		return nil, err
	}
	return h.track(conn)
}

func (h *programHop) dial(ctx context.Context) (net.Conn, error) {
	if h.isClosed() {
		return nil, ErrClosed
	}
	select {
	case <-h.exited:
		return nil, h.ended()
	default:
	}
	address := farAddress(h.far)
	before := strings.Count(h.stderr.String(), "open failed")
	conn, err := muxStdioForward(ctx, h.ctl, h.far.Host, h.far.Port)
	var refused *muxRefusal
	switch {
	case err == nil:
		return conn, nil
	case errors.As(err, &refused):
		// The master has written the host's reason, or is about to.
		reason := refused.reason
		if line, ok := h.stderr.waitFor(reportWait, func(s string) (string, bool) {
			if strings.Count(s, "open failed") <= before {
				return "", false
			}
			return lastOpenFailure(s), true
		}); ok && line != "" {
			reason = line
		}
		message := fmt.Sprintf("the ssh host refused to open %s: %s", address, reason)
		h.mu.Lock()
		h.refusal = message
		h.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrRefused, message)
	}
	select {
	case <-h.exited:
		return nil, h.ended()
	default:
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("opening %s: %w", address, err)
}

// ended is the error for a master that has exited.
func (h *programHop) ended() error {
	if report := cleanSSHOutput(h.stderr.String()); report != "" {
		return fmt.Errorf("%w: %s", ErrClosed, report)
	}
	return ErrClosed
}

func (h *programHop) ToolSocket(name string) (string, error) {
	return h.serve(name, h.dial)
}

// Diagnostic is the SSH host's last refusal, else what ssh has printed.
func (h *programHop) Diagnostic() string {
	h.mu.Lock()
	refusal := h.refusal
	h.mu.Unlock()
	if refusal != "" {
		return refusal
	}
	return cleanSSHOutput(h.stderr.String())
}

// Close ends the tool sockets and connections, then the master, and
// removes the control socket's directory. It is safe to call more than
// once.
func (h *programHop) Close() error {
	h.closeOnce.Do(func() {
		_, err := h.close()
		h.stopAll()
		select {
		case <-h.exited:
		case <-time.After(5 * time.Second):
			// WaitDelay has run out too: kill it outright.
			_ = h.cmd.Process.Kill()
			<-h.exited
		}
		h.closeErr = errors.Join(err, os.RemoveAll(h.dir))
	})
	return h.closeErr
}

// lastOpenFailure is the host's reason from the last line in which ssh says
// a channel failed to open ("channel 2: open failed: administratively
// prohibited: open failed").
func lastOpenFailure(output string) string {
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if _, reason, ok := strings.Cut(lines[i], "open failed: "); ok {
			return strings.TrimSpace(reason)
		}
	}
	return ""
}

// cleanSSHOutput drops lines that say nothing about what went wrong, and
// joins the rest.
func cleanSSHOutput(output string) string {
	var kept []string
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.Contains(line, "setsockopt TCP_NODELAY") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "; ")
}

// watchedBuffer is a buffer safe to write from the process's output copier
// while another goroutine reads it, and that can be waited on to change.
type watchedBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	changed chan struct{}
}

func newWatchedBuffer() *watchedBuffer {
	return &watchedBuffer{changed: make(chan struct{})}
}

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

// waitFor waits up to timeout for the buffer's content to satisfy check,
// and returns what check made of it.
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

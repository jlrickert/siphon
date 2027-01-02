// Package proc runs client programs: a dump piped into a load, or into a
// writer, or a reader piped into a load, counting the bytes as they pass.
//
// It knows nothing of engines beyond engine.ToolCall. Where a program is
// found is decided by Find, with the lookup given, so a test can say where
// tools are.
//
// When the source of a pipe fails, its sink is killed before it sees the end
// of its input, so a load never commits half a dump. Programs are looked for
// and run on the host, with the os packages: the exception to the rule that
// I/O goes through the runtime.
package proc

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
)

// waitDelay is how long a command's output is waited for after the command
// itself is gone.
const waitDelay = 2 * time.Second

// ErrToolNotFound is returned when a client program is not installed.
var ErrToolNotFound = errors.New("client tool not found")

// ErrRefused is the failure of a program that carried on past errors and did
// all it could of the rest.
var ErrRefused = errors.New("part of it was refused")

// Command is a program to run. Path is its executable; Env holds what it
// needs beyond the environment siphon runs in.
type Command struct {
	Path string
	Args []string
	Env  []string
	// Refused is set for a program that ends as if nothing were wrong after
	// errors, and tells from its error output that there were: as the sink of
	// a pipe it then fails with ErrRefused.
	Refused func(stderr string) bool
}

// Name is the program's base name, for messages.
func (c Command) Name() string { return filepath.Base(c.Path) }

// LookFunc finds an executable by its name, as exec.LookPath does.
type LookFunc func(name string) (string, error)

// LookPath returns the lookup on the runtime's PATH, the one its programs are
// given. A name with a slash in it is a path. Programs are run on the host,
// so what it returns is a host path. A PATH entry that is not absolute is
// passed over: it would be whatever lies in the working directory.
func LookPath(rt *toolkit.Runtime) LookFunc {
	return func(name string) (string, error) {
		if strings.ContainsRune(name, filepath.Separator) {
			if !executable(name) {
				return "", fmt.Errorf("%s is not an executable", name)
			}
			return name, nil
		}
		for _, dir := range filepath.SplitList(rt.Get("PATH")) {
			if path := filepath.Join(dir, name); filepath.IsAbs(path) && executable(path) {
				return path, nil
			}
		}
		return "", fmt.Errorf("%s was not found on the PATH", name)
	}
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// Find returns the path of the client program tool, which may also go by
// the names in aliases (mysqldump for mariadb-dump): the one overrides name
// for tool or any alias, or else the first of tool and its aliases, in
// order, that look finds.
func Find(tool string, aliases []string, overrides map[string]string, look LookFunc) (string, error) {
	names := append([]string{tool}, aliases...)
	for _, name := range names {
		if path := overrides[name]; path != "" {
			return path, nil
		}
	}
	for _, name := range names {
		if path, err := look(name); err == nil && path != "" {
			return path, nil
		}
	}
	return "", fmt.Errorf("%w: %s (looked for %s on the PATH; a connection's tools setting can name its path)",
		ErrToolNotFound, tool, strings.Join(names, ", "))
}

// Files are a plan's private files: the path on this host of each, by the
// name its commands use in engine.FileRef.
type Files map[string]string

// Expand replaces every file reference in s by the file's path.
func (f Files) Expand(s string) string {
	if len(f) == 0 || !strings.Contains(s, "{file:") {
		return s
	}
	pairs := make([]string, 0, 2*len(f))
	for name, path := range f {
		pairs = append(pairs, engine.FileRef(name), path)
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

// Prepare makes a planned call runnable: path is the program's executable,
// and file references in its arguments and its environment become paths.
func Prepare(call engine.ToolCall, path string, files Files) Command {
	expand := func(values []string) []string {
		if values == nil {
			return nil
		}
		out := make([]string, len(values))
		for i, value := range values {
			out[i] = files.Expand(value)
		}
		return out
	}
	return Command{Path: path, Args: expand(call.Args), Env: expand(call.Env)}
}

// Pipe is a stream from one program into another, or into a writer.
type Pipe struct {
	// Source writes the stream on its standard output. When it is nil the
	// stream is read from In, and when that is nil too it is only Prologue.
	Source *Command
	In     io.Reader
	// Prologue is written to the destination before the stream.
	Prologue string
	// Rewrite, when set, copies the stream to the destination, changing it
	// on the way. The prologue is not rewritten.
	Rewrite engine.Rewrite
	// Sink reads the stream on its standard input. When it is nil the
	// stream goes to Out.
	Sink *Command
	Out  io.Writer
	// Progress, when set, is added to as bytes reach the destination, so
	// they can be read while the pipe runs.
	Progress *atomic.Int64
}

// Run runs a pipe to completion and returns how many bytes reached the
// destination.
//
// When the source fails the sink is killed instead of being left to finish,
// so it never acts on a stream that stops in the middle. A sink that exits
// by itself with an error is reported over the broken pipe it leaves the
// source with.
func Run(ctx context.Context, rt *toolkit.Runtime, p Pipe) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	out := p.Out
	var sink *exec.Cmd
	var sinkIn io.WriteCloser
	var sinkErr tailBuffer
	if p.Sink != nil {
		sink = command(ctx, rt, *p.Sink)
		if sink.Stderr = &sinkErr; p.Sink.Refused != nil {
			sinkErr.limit = onwardLimit
		}
		var err error
		if sinkIn, err = sink.StdinPipe(); err != nil {
			return 0, err
		}
		if err := sink.Start(); err != nil {
			return 0, fmt.Errorf("starting %s: %w", p.Sink.Name(), err)
		}
		out = sinkIn
	}
	if out == nil {
		out = io.Discard
	}
	counter := &countingWriter{w: out, live: p.Progress}

	feedErr := feed(ctx, rt, p, counter)
	if sink == nil {
		return counter.n, feedErr
	}

	if feedErr != nil {
		// Kill the sink before it sees the end of its input: a program told
		// to stop by the context is stopped only some time later, and could
		// act on a stream that stops in the middle first.
		_ = kill(sink)
		cancel()
	}
	_ = sinkIn.Close()
	waitErr := sink.Wait()

	// A sink that exited by itself explains a failed write better than the
	// broken pipe does. One that was killed has no exit code.
	var exit *exec.ExitError
	if errors.As(waitErr, &exit) && exit.ExitCode() > 0 {
		return counter.n, describe(*p.Sink, waitErr, &sinkErr)
	}
	if feedErr != nil {
		return counter.n, feedErr
	}
	if waitErr != nil {
		return counter.n, describe(*p.Sink, waitErr, &sinkErr)
	}
	if p.Sink.Refused != nil && p.Sink.Refused(sinkErr.String()) {
		return counter.n, describe(*p.Sink, ErrRefused, &sinkErr)
	}
	return counter.n, nil
}

// feed writes the prologue and the stream to w.
func feed(ctx context.Context, rt *toolkit.Runtime, p Pipe, w io.Writer) error {
	if p.Prologue != "" {
		if _, err := io.WriteString(w, p.Prologue); err != nil {
			return err
		}
	}
	copyStream := func(r io.Reader) error {
		if p.Rewrite != nil {
			return p.Rewrite(r, w)
		}
		_, err := io.Copy(w, r)
		return err
	}
	if p.Source == nil {
		if p.In == nil {
			return nil
		}
		return copyStream(p.In)
	}

	source := command(ctx, rt, *p.Source)
	var sourceErr tailBuffer
	source.Stderr = &sourceErr
	stdout, err := source.StdoutPipe()
	if err != nil {
		return err
	}
	if err := source.Start(); err != nil {
		return fmt.Errorf("starting %s: %w", p.Source.Name(), err)
	}

	// Killing the source does not end the stream while anything it started
	// still holds the pipe; closing our end does.
	stop := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stop()

	copyErr := copyStream(stdout)
	if copyErr != nil {
		// Nothing reads the source any more; stop it so Wait returns.
		_ = kill(source)
		_ = stdout.Close()
	}
	waitErr := source.Wait()
	if copyErr != nil {
		return copyErr
	}
	if waitErr != nil {
		return describe(*p.Source, waitErr, &sourceErr)
	}
	return nil
}

// Output runs a command and returns what it wrote to standard output. A
// failure is reported with the end of its error output, never with its
// standard output.
func Output(ctx context.Context, rt *toolkit.Runtime, c Command) (string, error) {
	cmd := command(ctx, rt, c)
	var stderr tailBuffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", describe(c, err, &stderr)
	}
	return string(out), nil
}

func command(ctx context.Context, rt *toolkit.Runtime, c Command) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.Path, c.Args...)
	cmd.Env = append(rt.Environ(), c.Env...)
	// A tool may be a wrapper script; what it started can outlive it and
	// keep its output open. Do not wait on that for long.
	cmd.WaitDelay = waitDelay
	// So it is put in a process group of its own, and stopped as one.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return kill(cmd) }
	return cmd
}

// kill stops a command that was started, and everything it started: a
// wrapper's client would otherwise see its input end, and commit what it was
// given of a dump. It is done more than once, as a program that is being
// started at that moment can be missed.
func kill(cmd *exec.Cmd) error {
	for try := range 5 {
		if try > 0 {
			time.Sleep(10 * time.Millisecond)
		}
		switch err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); {
		case errors.Is(err, syscall.ESRCH), errors.Is(err, syscall.EPERM):
			// Nothing is left of it, or only what has ended.
			return os.ErrProcessDone
		case err != nil:
			return err
		}
	}
	return nil
}

// ToolError is the failure of a client program.
type ToolError struct {
	// Program is the program's base name.
	Program string
	// Err is how the program ended.
	Err error
	// Stderr is the end of what the program wrote to standard error.
	Stderr string
}

func (e *ToolError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("%s: %v: %s", e.Program, e.Err, e.Stderr)
	}
	return fmt.Sprintf("%s: %v", e.Program, e.Err)
}

func (e *ToolError) Unwrap() error { return e.Err }

// describe turns a command's failure into an error carrying what the command
// said about it.
func describe(c Command, err error, stderr *tailBuffer) error {
	return &ToolError{Program: c.Name(), Err: err, Stderr: stderr.String()}
}

type countingWriter struct {
	w    io.Writer
	n    int64
	live *atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	if c.live != nil {
		c.live.Add(int64(n))
	}
	return n, err
}

// tailBuffer keeps the end of what is written to it, enough to explain a
// failure without holding a tool's whole output. exec copies a program's
// error output into it from one goroutine and reads it only after Wait.
type tailBuffer struct {
	buf []byte
	// limit is how much is kept; zero is tailLimit.
	limit int
}

const (
	tailLimit = 4 << 10
	// onwardLimit is for a program that carries on after an error: it says
	// one thing after another, and all of them matter.
	onwardLimit = 1 << 20
)

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if limit := cmp.Or(t.limit, tailLimit); len(t.buf) > 2*limit {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-limit:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	b := t.buf
	if limit := cmp.Or(t.limit, tailLimit); len(b) > limit {
		b = b[len(b)-limit:]
	}
	return string(bytes.TrimSpace(b))
}

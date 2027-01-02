package ssh

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/sshtest"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// atTerminal is what the test binary is told when it runs as a program a
// person started.
type atTerminal struct {
	Route   engine.SSHRoute
	Far     engine.Address
	Options Options
}

const atTerminalEnv = "SSH_TEST_AT_TERMINAL"

func TestMain(m *testing.M) {
	if told := os.Getenv(atTerminalEnv); told != "" {
		if err := runAtTerminal(told); err != nil {
			fmt.Println("failed:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runAtTerminal opens a hop, waits for a Ctrl-C, and then still uses it.
func runAtTerminal(told string) error {
	var in atTerminal
	if err := json.Unmarshal([]byte(told), &in); err != nil {
		return err
	}
	rt, err := toolkit.NewTestRuntime("", os.TempDir(), "nobody")
	if err != nil {
		return err
	}
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt)
	hop, err := Open(context.Background(), rt, in.Route, in.Far, in.Options)
	if err != nil {
		return err
	}
	group, err := unix.IoctlGetInt(int(os.Stdin.Fd()), unix.TIOCGPGRP)
	if err != nil {
		return err
	}
	fmt.Println("logged in, terminal is mine:", group == unix.Getpgrp())
	<-interrupted
	time.Sleep(200 * time.Millisecond) // for ssh to have quit on it too
	conn, err := hop.Dial(context.Background())
	if err != nil {
		return err
	}
	if _, err := conn.Write([]byte("bye")); err != nil {
		return err
	}
	answer := make([]byte, 64)
	n, err := conn.Read(answer)
	fmt.Println("after the interrupt:", string(answer[:n]))
	if err != nil {
		return err
	}
	return hop.Close()
}

// startAtTerminal runs this binary at a terminal of its own, and returns
// the terminal and what waits for the program.
func startAtTerminal(t *testing.T, f *sshFixture) (*os.File, func() error) {
	t.Helper()
	in := atTerminal{Route: f.route, Far: f.far, Options: Options{Interactive: true, Program: sshProgram(t), TempDir: f.root}}
	config, err := f.rt.HostPath(in.Route.ConfigFile)
	require.NoError(t, err)
	in.Route.ConfigFile = config
	told, err := json.Marshal(in)
	require.NoError(t, err)
	self, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, self)
	cmd.Env = append(os.Environ(), atTerminalEnv+"="+string(told), "SSH_AUTH_SOCK=", "DISPLAY=", "SSH_ASKPASS=")
	terminal, err := pty.StartWithAttrs(cmd, nil, &syscall.SysProcAttr{Setsid: true, Setctty: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = terminal.Close() })
	return terminal, cmd.Wait
}

// readUntil reads what the terminal shows until it holds text.
func readUntil(t *testing.T, terminal *bufio.Reader, text string) {
	t.Helper()
	var shown strings.Builder
	for !strings.Contains(shown.String(), text) {
		b, err := terminal.ReadByte()
		require.NoError(t, err, "waiting for %q, the terminal shows %q", text, shown.String())
		shown.WriteByte(b)
	}
}

// ssh asks for a passphrase at the terminal, and a Ctrl-C once it is logged
// in is siphon's alone: the connection is still there to clean up through.
func TestOpen_AtATerminal(t *testing.T) {
	t.Parallel()
	const passphrase = "open sesame"
	f := newSSHFixtureWith(t, passphrase)
	terminal, wait := startAtTerminal(t, f)
	shown := bufio.NewReader(terminal)

	readUntil(t, shown, "Enter passphrase for key")
	_, err := terminal.Write([]byte(passphrase + "\n"))
	require.NoError(t, err)
	readUntil(t, shown, "logged in, terminal is mine: true")
	_, err = terminal.Write([]byte{3}) // Ctrl-C
	require.NoError(t, err)
	readUntil(t, shown, "after the interrupt: echo: bye")
	require.NoError(t, wait())
	requireEmpty(t, f.root)
}

// A Ctrl-C at the prompt gives up.
func TestOpen_InterruptedAtThePrompt(t *testing.T) {
	t.Parallel()
	f := newSSHFixtureWith(t, "open sesame")
	terminal, wait := startAtTerminal(t, f)
	shown := bufio.NewReader(terminal)
	readUntil(t, shown, "Enter passphrase for key")
	// ssh misses one that comes between its prompt and its reading the answer,
	// so it is pressed until it is heard.
	heard := make(chan struct{})
	defer close(heard)
	go func() {
		for {
			_, _ = terminal.Write([]byte{3})
			select {
			case <-heard:
				return
			case <-time.After(time.Second):
			}
		}
	}()
	readUntil(t, shown, "failed: ssh hop: ")
	require.Error(t, wait())
	requireEmpty(t, f.root)
	require.Zero(t, f.server.Channels())
}

// With nobody at a terminal, ssh is never left waiting for an answer.
func TestOpen_WithNobodyThere(t *testing.T) {
	t.Parallel()
	f := newSSHFixtureWith(t, "open sesame")
	_, err := Open(context.Background(), f.rt, f.route, f.far, Options{Program: sshProgram(t), TempDir: f.root})
	require.ErrorIs(t, err, ErrLogin)
	require.ErrorContains(t, err, "Permission denied")
	requireEmpty(t, f.root)

	f = newSSHFixture(t)
	hop, err := Open(context.Background(), f.rt, f.route, f.far, Options{Program: sshProgram(t), TempDir: f.root})
	require.NoError(t, err)
	defer func() { _ = hop.Close() }()
	conn, err := hop.Dial(context.Background())
	require.NoError(t, err)
	require.Equal(t, "echo: hi", sshtest.RoundTrip(t, conn, "hi"))
	group, err := syscall.Getpgid(hop.cmd.Process.Pid)
	require.NoError(t, err)
	require.NotEqual(t, syscall.Getpgrp(), group)
}

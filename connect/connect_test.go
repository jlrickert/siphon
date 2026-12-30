package connect_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/sshtest"
	"github.com/stretchr/testify/require"
)

// The test binary is also the password command the tests run.
func TestMain(m *testing.M) {
	switch os.Getenv("CONNECT_TEST_HELPER") {
	case "print":
		fmt.Print("hunter2\r\nnot the password\n")
		os.Exit(0)
	case "fail":
		fmt.Print("hunter2\n")
		fmt.Fprint(os.Stderr, "the vault is locked\n")
		os.Exit(3)
	case "silent":
		os.Exit(0)
	case "count":
		// Each run leaves a line in the file the environment names.
		f, err := os.OpenFile(os.Getenv("CONNECT_TEST_COUNT"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			os.Exit(4)
		}
		_, _ = fmt.Fprintln(f, "ran")
		_ = f.Close()
		fmt.Print("counted\n")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// helper returns the argv that runs this binary as the helper named. The
// command runs in the runtime's environment, not the test's. The name is in
// the argv too, after the flags, as a connector knows a command by its argv.
func helper(t *testing.T, rt *toolkit.Runtime, name string) engine.Command {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, rt.Set("CONNECT_TEST_HELPER", name))
	return engine.Command{Argv: []string{self, "-test.run=^$", "--", name}}
}

// echoServer accepts connections and writes back what it reads.
func echoServer(t *testing.T, network, address string) net.Listener {
	t.Helper()
	l, err := net.Listen(network, address)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return l
}

func roundTrip(t *testing.T, l engine.Link) {
	t.Helper()
	conn, err := l.Dial(context.Background())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.Write([]byte("ping"))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(conn, buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf))
}

func TestDirect_TCP(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	l := echoServer(t, "tcp", "127.0.0.1:0")
	addr := l.Addr().(*net.TCPAddr)
	target := engine.Target{
		Name: "dev", Kind: engine.MariaDB, User: "app",
		Address:    engine.Address{Host: "127.0.0.1", Port: addr.Port},
		Credential: engine.Password{Value: "hunter2"},
		Tools:      map[string]string{"mariadb": "/opt/mariadb"},
	}
	c := connect.Direct(sb.Runtime())

	link, err := c.Connect(context.Background(), target, engine.Need{Database: "shop"})
	require.NoError(t, err)
	defer func() { _ = link.Close() }()
	roundTrip(t, link)
	require.Equal(t, engine.Login{User: "app", Password: "hunter2"}, link.Login())
	require.Equal(t, engine.ToolAccess{}, link.Tools(), "no tools were asked for")
	require.Empty(t, link.Diagnostic())

	link, err = c.Connect(context.Background(), target, engine.Need{Database: "shop", Tools: true})
	require.NoError(t, err)
	require.Equal(t, engine.ToolAccess{
		Host: "127.0.0.1", Port: addr.Port, Database: "shop",
		Login: engine.Login{User: "app", Password: "hunter2"},
	}, link.Tools())
	require.NoError(t, link.Close())
	require.NoError(t, link.Close(), "closing twice is no failure")

	_, err = c.Connect(context.Background(), engine.Target{Name: "x", Address: engine.Address{Host: "db"}}, engine.Need{})
	require.ErrorIs(t, err, connect.ErrNoAddress)
}

func TestDirect_UnixSocket(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	dir, err := os.MkdirTemp("", "siphon-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "db.sock")
	echoServer(t, "unix", socket)

	link, err := connect.Direct(sb.Runtime()).Connect(context.Background(),
		engine.Target{Name: "local", Address: engine.Address{Socket: socket}, User: "me"}, engine.Need{Database: "shop", Tools: true})
	require.NoError(t, err)
	defer func() { _ = link.Close() }()
	roundTrip(t, link)
	require.Equal(t, socket, link.Tools().Socket)
	require.Equal(t, engine.Login{User: "me"}, link.Login())
}

func TestDirect_File(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	target := engine.Target{Name: "lite", Kind: engine.SQLite, Address: engine.Address{Path: "/data/app.db"}}

	// The file's path is there for the engine whatever was asked for, as the
	// host knows it.
	link, err := connect.Direct(rt).Connect(context.Background(), target, engine.Need{})
	require.NoError(t, err)
	host, err := rt.HostPath("/data/app.db")
	require.NoError(t, err)
	require.Equal(t, host, link.Tools().Path)
	_, err = link.Dial(context.Background())
	require.ErrorIs(t, err, engine.ErrUnsupported)
	require.NoError(t, link.Close())
}

func TestDirect_PasswordCommand(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	l := echoServer(t, "tcp", "127.0.0.1:0")
	target := engine.Target{
		Name: "dev", User: "app",
		Address: engine.Address{Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port},
	}
	c := connect.Direct(sb.Runtime())

	target.Credential = helper(t, sb.Runtime(), "print")
	link, err := c.Connect(context.Background(), target, engine.Need{})
	require.NoError(t, err)
	require.Equal(t, "hunter2", link.Login().Password, "the first line, without its line ending")
	require.NoError(t, link.Close())

	target.Credential = helper(t, sb.Runtime(), "fail")
	_, err = c.Connect(context.Background(), target, engine.Need{})
	require.ErrorIs(t, err, connect.ErrPasswordCommand)
	require.ErrorContains(t, err, "the vault is locked")
	require.NotContains(t, err.Error(), "hunter2", "what the command printed is never in an error")

	target.Credential = helper(t, sb.Runtime(), "silent")
	_, err = c.Connect(context.Background(), target, engine.Need{})
	require.ErrorContains(t, err, "printed no password")

	// A program with no path is looked for on the runtime's PATH.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "print-password"), []byte("#!/bin/sh\necho from the script\n"), 0o700))
	require.NoError(t, sb.Runtime().Set("PATH", dir))
	target.Credential = engine.Command{Argv: []string{"print-password"}}
	link, err = c.Connect(context.Background(), target, engine.Need{})
	require.NoError(t, err)
	require.Equal(t, "from the script", link.Login().Password)
	target.Credential = engine.Command{Argv: []string{"no-such-program"}}
	_, err = c.Connect(context.Background(), target, engine.Need{})
	require.ErrorContains(t, err, "not found on the PATH")

	target.Credential = engine.Command{}
	_, err = c.Connect(context.Background(), target, engine.Need{})
	require.ErrorIs(t, err, connect.ErrPasswordCommand)
}

// A password command is run once for the connector, however many links
// need it, and run again after it failed.
func TestDirect_PasswordCommandRunsOnce(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	l := echoServer(t, "tcp", "127.0.0.1:0")
	target := engine.Target{
		Name: "dev", User: "app",
		Address: engine.Address{Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port},
	}
	count := filepath.Join(t.TempDir(), "runs")
	require.NoError(t, rt.Set("CONNECT_TEST_COUNT", count))
	target.Credential = helper(t, rt, "count")
	runs := func() int {
		data, err := os.ReadFile(count)
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		require.NoError(t, err)
		return len(strings.Split(strings.TrimSpace(string(data)), "\n"))
	}

	c := connect.Direct(rt)
	for _, need := range []engine.Need{{Database: "shop", Tools: true}, {}, {Database: "shop"}} {
		link, err := c.Connect(context.Background(), target, need)
		require.NoError(t, err)
		require.Equal(t, "counted", link.Login().Password)
		require.NoError(t, link.Close())
	}
	require.Equal(t, 1, runs())

	// Another connector, another command run.
	_, err := connect.Direct(rt).Connect(context.Background(), target, engine.Need{})
	require.NoError(t, err)
	require.Equal(t, 2, runs())

	// A failure is not remembered.
	failing := connect.Direct(rt)
	failed := helper(t, rt, "fail")
	target.Credential = failed
	_, err = failing.Connect(context.Background(), target, engine.Need{})
	require.ErrorIs(t, err, connect.ErrPasswordCommand)
	require.NoError(t, rt.Set("CONNECT_TEST_HELPER", "print"))
	link, err := failing.Connect(context.Background(), target, engine.Need{})
	require.NoError(t, err)
	require.Equal(t, "hunter2", link.Login().Password)
}

// Behind an SSH host the driver and the tools go through one hop, and what
// fails there is ErrSSH.
func TestDirect_ThroughAnSSHHost(t *testing.T) {
	t.Parallel()
	program, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh program here")
	}
	rt := sandbox.NewSandbox(t, nil).Runtime()
	l := echoServer(t, "tcp", "127.0.0.1:0")
	signer, key := sshtest.NewKey(t, "")
	server := sshtest.Start(t, signer.PublicKey(), l.Addr().String())
	host, port := server.HostPort(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "id"), key, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "known_hosts"), []byte(server.KnownHostsLine()), 0o600))
	require.NoError(t, rt.Mkdir("/ssh", 0o700, true))
	require.NoError(t, rt.WriteFile("/ssh/config", fmt.Appendf(nil,
		"Host hop\n HostName %s\n Port %d\n User tunnel\n IdentityFile %s/id\n IdentitiesOnly yes\n UserKnownHostsFile %s/known_hosts\n StrictHostKeyChecking yes\n",
		host, port, dir, dir), 0o600))
	target := engine.Target{
		Name: "remote", User: "app", Via: engine.SSHRoute{Host: "hop", ConfigFile: "/ssh/config"},
		Address: engine.Address{Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port},
	}
	ctx, c := context.Background(), connect.Direct(rt)

	require.NoError(t, rt.Set("PATH", t.TempDir()))
	_, err = c.Connect(ctx, target, engine.Need{})
	require.ErrorIs(t, err, connect.ErrSSH)
	require.EqualError(t, err, "remote: ssh hop: no ssh program is installed: ssh was not found on the PATH")
	require.NoError(t, rt.Set("PATH", filepath.Dir(program)))

	link, err := c.Connect(ctx, target, engine.Need{Database: "shop", Tools: true, ToolSocket: ".s.PGSQL.5432"})
	require.NoError(t, err)
	roundTrip(t, link)
	tools := link.Tools()
	require.Empty(t, tools.Host)
	require.Equal(t, ".s.PGSQL.5432", filepath.Base(tools.Socket))
	conn, err := net.Dial("unix", tools.Socket)
	require.NoError(t, err)
	_, err = conn.Write([]byte("tool"))
	require.NoError(t, err)
	answer := make([]byte, 4)
	_, err = io.ReadFull(conn, answer)
	require.NoError(t, err)
	require.Equal(t, "tool", string(answer))
	require.Empty(t, link.Diagnostic())
	require.NoError(t, link.Close())
	require.NoError(t, link.Close(), "closing twice is no failure")
	require.NoFileExists(t, tools.Socket)
	_, err = link.Dial(ctx)
	require.ErrorIs(t, err, connect.ErrSSH)

	target.Address.Port = 9
	link, err = c.Connect(ctx, target, engine.Need{})
	require.NoError(t, err)
	_, err = link.Dial(ctx)
	require.ErrorIs(t, err, connect.ErrSSH)
	require.Contains(t, link.Diagnostic(), "administratively prohibited")
	require.NoError(t, link.Close())

	target.Address = engine.Address{Path: "/shop.db"}
	_, err = c.Connect(ctx, target, engine.Need{})
	require.ErrorIs(t, err, engine.ErrUnsupported)
}

package ssh

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/sshtest"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh/knownhosts"
)

// open opens a hop to far through the fixture's host.
func (f *sshFixture) open(t *testing.T, far engine.Address) *Hop {
	t.Helper()
	hop, err := Open(context.Background(), f.rt, f.route, far, Options{Program: sshProgram(t), TempDir: f.root})
	require.NoError(t, err)
	t.Cleanup(func() { _ = hop.Close() })
	return hop
}

func TestHop_RoundTrip(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.open(t, f.far)

	conn, err := hop.Dial(context.Background())
	require.NoError(t, err)
	require.Equal(t, "echo: hello", sshtest.RoundTrip(t, conn, "hello"))
	require.Equal(t, "echo: again", sshtest.RoundTrip(t, conn, "again"))
	require.Equal(t, 1, f.server.Channels())

	// The connection is a socket of its own, with deadlines.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	_, err = conn.Read(make([]byte, 1))
	var timeout net.Error
	require.ErrorAs(t, err, &timeout)
	require.True(t, timeout.Timeout())

	// Closing it ends its channel, and the master stays up for the next.
	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool { return f.server.Channels() == 0 }, 5*time.Second, 10*time.Millisecond)
	again, err := hop.Dial(context.Background())
	require.NoError(t, err)
	require.Equal(t, "echo: more", sshtest.RoundTrip(t, again, "more"))
	require.Empty(t, hop.Diagnostic())

	// Closing the hop ends the master, its connections, and its directory.
	require.NoError(t, hop.Close())
	require.NoError(t, hop.Close())
	requireExited(t, hop)
	_, err = again.Read(make([]byte, 1))
	require.Error(t, err, "the hop closed what it had handed out")
	requireEmpty(t, f.root)
	_, err = hop.Dial(context.Background())
	require.ErrorIs(t, err, ErrClosed)
}

func TestHop_ManyAtOnce(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.open(t, f.far)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			conn, err := hop.Dial(context.Background())
			if err != nil {
				t.Errorf("dial %d: %v", i, err)
				return
			}
			defer func() { _ = conn.Close() }()
			message := "job " + strconv.Itoa(i)
			if got := sshtest.RoundTrip(t, conn, message); got != "echo: "+message {
				t.Errorf("got %q", got)
			}
		})
	}
	wg.Wait()
}

func requireExited(t *testing.T, hop *Hop) {
	t.Helper()
	select {
	case <-hop.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the ssh program was left running")
	}
}

func TestHop_RefusedDestination(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.open(t, engine.Address{Host: "localhost", Port: 9})

	// The refusal is the SSH host's, in its words, and Dial says so itself.
	_, err := hop.Dial(context.Background())
	require.ErrorIs(t, err, ErrRefused)
	require.ErrorContains(t, err, "the ssh host refused to open localhost:9")
	require.ErrorContains(t, err, "administratively prohibited")
	require.Contains(t, hop.Diagnostic(), "refused to open localhost:9: administratively prohibited")

	// The master is still up, and refuses again.
	_, err = hop.Dial(context.Background())
	require.ErrorIs(t, err, ErrRefused)

	// Once a connection was made, what was refused before explains nothing.
	hop.far = f.far
	conn, err := hop.Dial(context.Background())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.Empty(t, hop.Diagnostic())
}

func TestHop_ToolSocket(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.open(t, f.far)

	socket, err := hop.ToolSocket(".s.PGSQL.5432")
	require.NoError(t, err)
	require.Equal(t, ".s.PGSQL.5432", filepath.Base(socket))
	info, err := os.Stat(filepath.Dir(socket))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	// Several connections at once, each carried on its own.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			conn, err := net.Dial("unix", socket)
			if err != nil {
				t.Errorf("connect %d: %v", i, err)
				return
			}
			defer func() { _ = conn.Close() }()
			message := "tool " + strconv.Itoa(i)
			if got := sshtest.RoundTrip(t, conn, message); got != "echo: "+message {
				t.Errorf("got %q", got)
			}
		})
	}
	wg.Wait()

	// Any name will do when the engine does not care.
	other, err := hop.ToolSocket("")
	require.NoError(t, err)
	require.NotEqual(t, filepath.Dir(socket), filepath.Dir(other))

	_, err = hop.ToolSocket("../escape")
	require.ErrorContains(t, err, "invalid socket name")

	open, err := net.Dial("unix", socket)
	require.NoError(t, err)
	require.Equal(t, "echo: open", sshtest.RoundTrip(t, open, "open"))
	require.NoError(t, hop.Close())
	_, err = net.Dial("unix", socket)
	require.Error(t, err)
	require.NoError(t, open.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = open.Read(make([]byte, 1))
	require.Error(t, err)
	requireEmpty(t, f.root)
	_, err = hop.ToolSocket("again.sock")
	require.ErrorIs(t, err, ErrClosed)
}

// A connection that is done sending still gets its answer, through Dial
// and through a tool socket alike.
func TestHop_HalfClose(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.open(t, f.far)

	conn, err := hop.Dial(context.Background())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	requireHalfClose(t, conn)

	socket, err := hop.ToolSocket("")
	require.NoError(t, err)
	tool, err := net.Dial("unix", socket)
	require.NoError(t, err)
	defer func() { _ = tool.Close() }()
	requireHalfClose(t, tool)
}

func TestHop_RefusedThroughTheToolSocketIsExplained(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.open(t, engine.Address{Host: "localhost", Port: 9})
	socket, err := hop.ToolSocket("mysql.sock")
	require.NoError(t, err)

	conn, err := net.Dial("unix", socket)
	require.NoError(t, err)
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Read(make([]byte, 1))
	require.Error(t, err, "the connection is dropped")
	require.Contains(t, hop.Diagnostic(), "refused to open localhost:9: administratively prohibited")
}

func TestHop_HostKeys(t *testing.T) {
	t.Parallel()
	program := sshProgram(t)

	for name, known := range map[string]func(*testing.T, *sshFixture) []byte{
		"unknown": func(*testing.T, *sshFixture) []byte { return nil },
		"changed": func(t *testing.T, f *sshFixture) []byte {
			other, _ := sshtest.NewKey(t, "")
			return []byte(knownhosts.Line([]string{knownhosts.Normalize(f.server.Addr)}, other.PublicKey()) + "\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSSHFixture(t)
			require.NoError(t, f.rt.WriteFile("/keys/known_hosts", known(t, f), 0o600))
			_, err := Open(context.Background(), f.rt, f.route, f.far, Options{Program: program, TempDir: f.root})
			require.ErrorIs(t, err, ErrLogin)
			require.ErrorContains(t, err, "Host key verification failed")
			requireEmpty(t, f.root)
			// Nothing was added to known_hosts.
			content, err := f.rt.ReadFile("/keys/known_hosts")
			require.NoError(t, err)
			require.Equal(t, known(t, f) == nil, len(content) == 0)
		})
	}
}

func TestHop_ThatExitsReportsItsOutput(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	dir := t.TempDir()
	fake := filepath.Join(dir, "ssh")
	require.NoError(t, os.WriteFile(fake, []byte("#!/bin/sh\necho 'no route to host' >&2\nexit 255\n"), 0o700))

	// The account is whole by the time it is reported: no waiting it out,
	// and nothing left behind.
	_, err := Open(context.Background(), f.rt, f.route, f.far, Options{Program: fake, TempDir: f.root})
	require.EqualError(t, err, "ssh hop: ssh did not connect: no route to host")
	requireEmpty(t, f.root)
}

func TestHop_OpenStopsWithTheContext(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	dir := t.TempDir()
	fake := filepath.Join(dir, "ssh")
	// An ssh that never connects.
	require.NoError(t, os.WriteFile(fake, []byte("#!/bin/sh\nexec sleep 60\n"), 0o700))

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := Open(ctx, f.rt, f.route, f.far, Options{Program: fake, TempDir: f.root})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	requireEmpty(t, f.root)
}

func TestHop_ConnectionLost(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.open(t, f.far)

	f.server.Close()
	requireExited(t, hop)
	_, err := hop.Dial(context.Background())
	require.ErrorIs(t, err, ErrClosed)
	require.NoError(t, hop.Close())
	requireEmpty(t, f.root)
}

// appendConfig adds to the ssh configuration's only host.
func (f *sshFixture) appendConfig(t *testing.T, line string) {
	t.Helper()
	config, err := f.rt.ReadFile("/keys/config")
	require.NoError(t, err)
	require.NoError(t, f.rt.WriteFile("/keys/config", append(config, "  "+line+"\n"...), 0o600))
}

func TestHop_StaysInTheForeground(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	f.appendConfig(t, "ForkAfterAuthentication yes")
	hop := f.open(t, f.far)
	conn, err := hop.Dial(context.Background())
	require.NoError(t, err)
	require.Equal(t, "echo: hi", sshtest.RoundTrip(t, conn, "hi"))
	require.NoError(t, hop.Close())
	requireEmpty(t, f.root)
}

// An ssh that does not know the option is run again without it.
func TestHop_AnOlderSSH(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	old := filepath.Join(t.TempDir(), "ssh")
	require.NoError(t, os.WriteFile(old, []byte(`#!/bin/sh
case "$*" in *ForkAfter*)
	echo "command-line: line 0: Bad configuration option: forkafterauthentication" >&2
	exit 255
esac
exec `+sshProgram(t)+` "$@"
`), 0o700))
	hop, err := Open(context.Background(), f.rt, f.route, f.far, Options{Program: old, TempDir: f.root})
	require.NoError(t, err)
	require.NoError(t, hop.Close())
	requireEmpty(t, f.root)
}

// A proxy command that does not notice that ssh has gone goes with the hop.
func TestHop_CloseEndsItsProxyCommand(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	if _, err := exec.LookPath("nc"); err != nil {
		t.Skip("no nc here to be a proxy command with")
	}
	dir := t.TempDir()
	pid := filepath.Join(dir, "pid")
	proxy := filepath.Join(dir, "proxy")
	host, port := f.server.HostPort(t)
	require.NoError(t, os.WriteFile(proxy, fmt.Appendf(nil, `#!/bin/sh
trap '' HUP
echo $$ > %s
nc %s %d
exec sleep 60 </dev/null >/dev/null 2>&1
`, pid, host, port), 0o700))
	f.appendConfig(t, "ProxyCommand "+proxy)
	hop := f.open(t, f.far)
	written, err := os.ReadFile(pid)
	require.NoError(t, err)
	id, err := strconv.Atoi(strings.TrimSpace(string(written)))
	require.NoError(t, err)
	require.NoError(t, syscall.Kill(id, 0))

	start := time.Now()
	require.NoError(t, hop.Close())
	require.Less(t, time.Since(start), endWait)
	require.Eventually(t, func() bool { return syscall.Kill(id, 0) != nil }, 5*time.Second, 10*time.Millisecond)
	requireEmpty(t, f.root)
}

func TestMasterArgs(t *testing.T) {
	t.Parallel()

	args := masterArgs(engine.SSHRoute{
		Host: "bastion", Port: 2222, User: "deploy", IdentityFile: "/k/id", ConfigFile: "/k/config",
	}, true, noFork...)
	require.Equal(t, []string{
		"-N", "-M",
		"-o", "ControlPersist=no",
		"-o", "ClearAllForwardings=yes",
		"-o", "ServerAliveInterval=30",
		"-o", "ForkAfterAuthentication=no",
		"-o", "BatchMode=yes",
		"-F", "/k/config",
		"-i", "/k/id", "-o", "IdentitiesOnly=yes",
		"-p", "2222",
		"-l", "deploy",
		"--", "bastion",
	}, args)

	// Nothing optional is passed, so ssh's own configuration decides; a
	// person at the terminal may be asked.
	args = masterArgs(engine.SSHRoute{Host: "bastion"}, false)
	require.Equal(t, []string{
		"-N", "-M",
		"-o", "ControlPersist=no",
		"-o", "ClearAllForwardings=yes",
		"-o", "ServerAliveInterval=30",
		"--", "bastion",
	}, args)
	require.NotContains(t, strings.Join(args, " "), "StrictHostKeyChecking")
}

func TestCleanOutput(t *testing.T) {
	t.Parallel()

	output := "setsockopt TCP_NODELAY: Operation not supported on socket\n" +
		"channel 1: open failed: administratively prohibited: open failed\n\n"
	require.Equal(t, "channel 1: open failed: administratively prohibited: open failed", cleanOutput(output))
	require.Empty(t, cleanOutput(output, openFailed))
	require.Equal(t, "administratively prohibited: open failed", lastOpenFailure(output))
	require.Empty(t, lastOpenFailure("Connection closed\n"))
}

func TestWatchedBuffer(t *testing.T) {
	t.Parallel()
	b := newWatchedBuffer()
	found := func(s string) (string, bool) { return s, strings.Contains(s, "open failed") }

	// What comes a little later is waited for.
	go func() {
		time.Sleep(50 * time.Millisecond)
		_, _ = b.Write([]byte("channel 2: "))
		_, _ = b.Write([]byte("open failed: prohibited\n"))
	}()
	got, ok := b.waitFor(5*time.Second, found)
	require.True(t, ok)
	require.Contains(t, got, "prohibited")

	// What never comes is waited for only so long.
	_, ok = newWatchedBuffer().waitFor(30*time.Millisecond, found)
	require.False(t, ok)
}

func TestOpen_Refuses(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	ctx := context.Background()
	for name, route := range map[string]engine.SSHRoute{
		"no ssh host":           {},
		"ssh host is an option": {Host: "-oProxyCommand=evil"},
		"ssh user is an option": {Host: "hop", User: "-oProxyCommand=evil"},
		"a space in the host":   {Host: "hop -v"},
		"port out of range":     {Host: "hop", Port: 70000},
	} {
		_, err := Open(ctx, f.rt, route, f.far, Options{TempDir: f.root})
		require.ErrorContains(t, err, "ssh", name)
		require.NotErrorIs(t, err, ErrNoProgram, name)
	}
	for name, far := range map[string]engine.Address{
		"no host":           {Port: 3306},
		"no port":           {Host: "localhost"},
		"port out of range": {Host: "localhost", Port: 70000},
		"a socket":          {Socket: "/run/mysqld/mysqld.sock"},
		"a file":            {Path: "/data/app.db"},
	} {
		_, err := Open(ctx, f.rt, f.route, far, Options{TempDir: f.root})
		require.Error(t, err, name)
		require.NotErrorIs(t, err, ErrNoProgram, name)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := Open(cancelled, f.rt, f.route, f.far, Options{TempDir: f.root})
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, f.rt.Set("PATH", t.TempDir()))
	_, err = Open(ctx, f.rt, f.route, f.far, Options{TempDir: f.root})
	require.ErrorIs(t, err, ErrNoProgram)
	requireEmpty(t, f.root)
}

func TestSocketPath(t *testing.T) {
	t.Parallel()
	dir, err := newSocketDir(newRoot(t))
	require.NoError(t, err)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	path, err := socketPath(dir, ".s.PGSQL.5432", 0)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, ".s.PGSQL.5432"), path)
	for _, bad := range []string{"", ".", "..", "../x", "a/b"} {
		_, err := socketPath(dir, bad, 0)
		require.ErrorContains(t, err, "invalid socket name", bad)
	}
	_, err = socketPath(dir, strings.Repeat("x", maxSocketPath), 0)
	require.ErrorContains(t, err, "too long")
}

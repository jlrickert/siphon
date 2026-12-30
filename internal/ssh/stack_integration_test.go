//go:build integration

package ssh_test

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/ssh"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// The stack's hop: remote, an sshd that forwards only to localhost:3306
// (MariaDB) and localhost:5432 (PostgreSQL) on its own loopback, named
// siphon-remote in an ssh config the keys service wrote.

var (
	mariaFar = engine.Address{Host: "localhost", Port: 3306}
	pgFar    = engine.Address{Host: "localhost", Port: 5432}
)

// newRoot is a directory for the hop's sockets, checked for leftovers:
// a short path, as sockets need.
func newRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "it-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

func open(t *testing.T, rt *toolkit.Runtime, root string, route engine.SSHRoute, far engine.Address) *ssh.Hop {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hop, err := ssh.Open(ctx, rt, route, far, ssh.Options{TempDir: root})
	require.NoError(t, err)
	t.Cleanup(func() { _ = hop.Close() })
	return hop
}

// sshChildren counts the ssh programs this test process started that are
// still running.
func sshChildren(t *testing.T) int {
	t.Helper()
	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	require.NoError(t, err)
	parent := strconv.Itoa(os.Getpid())
	count := 0
	for _, stat := range stats {
		data, err := os.ReadFile(stat)
		if err != nil {
			continue // gone by the time it was read
		}
		// pid (comm) state ppid ...
		text := string(data)
		end := strings.LastIndexByte(text, ')')
		start := strings.IndexByte(text, '(')
		if start < 0 || end < start {
			continue
		}
		fields := strings.Fields(text[end+1:])
		if text[start+1:end] == "ssh" && len(fields) > 1 && fields[1] == parent {
			count++
		}
	}
	return count
}

// requireNothingLeftBehind checks that a hop that was closed left neither a
// directory in root nor an ssh program running.
func requireNothingLeftBehind(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries, "socket directories left behind")
	require.Eventually(t, func() bool { return sshChildren(t) == 0 }, 10*time.Second, 50*time.Millisecond,
		"an ssh program left running")
}

// mariaGreeting reads the handshake a MariaDB server sends first, and
// returns its version.
func mariaGreeting(t *testing.T, conn net.Conn) string {
	t.Helper()
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	header := make([]byte, 4)
	_, err := io.ReadFull(conn, header)
	require.NoError(t, err)
	size := int(header[0]) | int(header[1])<<8 | int(header[2])<<16
	body := make([]byte, size)
	_, err = io.ReadFull(conn, body)
	require.NoError(t, err)
	require.Equal(t, byte(10), body[0], "protocol version")
	version, _, _ := strings.Cut(string(body[1:]), "\x00")
	return version
}

// pgAnswer asks a PostgreSQL server for TLS, the one question it answers
// before any login, and returns its one-byte answer.
func pgAnswer(t *testing.T, conn net.Conn) byte {
	t.Helper()
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	request := binary.BigEndian.AppendUint32(nil, 8)
	request = binary.BigEndian.AppendUint32(request, 80877103)
	_, err := conn.Write(request)
	require.NoError(t, err)
	answer := make([]byte, 1)
	_, err = io.ReadFull(conn, answer)
	require.NoError(t, err)
	return answer[0]
}

// Both databases behind the hop are reached: the Go driver's way (Dial) and
// the client tools' (a tool socket, used by the real clients).
func TestStack_BothWays(t *testing.T) {
	rt := stacktest.Runtime(t)
	root := newRoot(t)

	t.Run("mariadb", func(t *testing.T) {
		hop := open(t, rt, root, stacktest.Remote(t), mariaFar)
		for range 3 {
			conn, err := hop.Dial(context.Background())
			require.NoError(t, err)
			require.Contains(t, mariaGreeting(t, conn), "MariaDB")
			require.NoError(t, conn.Close())
		}

		socket, err := hop.ToolSocket("mysqld.sock")
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), "mariadb", "--no-defaults", "--skip-ssl",
			"--protocol=socket", "--socket="+socket, "-u", stacktest.User, "-N", "-B", "-e", "SELECT 6*7")
		cmd.Env = append(os.Environ(), "MYSQL_PWD="+stacktest.Password)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		require.Equal(t, "42", strings.TrimSpace(string(out)))
		require.Empty(t, hop.Diagnostic())
		require.NoError(t, hop.Close())
	})

	t.Run("postgresql", func(t *testing.T) {
		hop := open(t, rt, root, stacktest.Remote(t), pgFar)
		conn, err := hop.Dial(context.Background())
		require.NoError(t, err)
		require.Contains(t, []byte("SN"), pgAnswer(t, conn))
		require.NoError(t, conn.Close())

		// PostgreSQL clients find a socket by its name in a
		// directory.
		socket, err := hop.ToolSocket(".s.PGSQL.5432")
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), "psql", "-h", filepath.Dir(socket), "-p", "5432",
			"-U", stacktest.User, "-d", "shop", "-At", "-c", "SELECT 6*7")
		cmd.Env = append(os.Environ(), "PGPASSWORD="+stacktest.Password, "PGCONNECT_TIMEOUT=10")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		require.Equal(t, "42", strings.TrimSpace(string(out)))
		require.NoError(t, hop.Close())
	})

	// The hop forwards to two ports; another is refused, in the
	// SSH host's words, both to Dial and through a tool socket.
	t.Run("refused", func(t *testing.T) {
		hop := open(t, rt, root, stacktest.Remote(t), engine.Address{Host: "localhost", Port: 3307})
		_, err := hop.Dial(context.Background())
		require.ErrorIs(t, err, ssh.ErrRefused)
		require.ErrorContains(t, err, "the ssh host refused to open localhost:3307")
		require.ErrorContains(t, err, "administratively prohibited")
		require.Contains(t, hop.Diagnostic(), "administratively prohibited")

		socket, err := hop.ToolSocket("")
		require.NoError(t, err)
		conn, err := net.Dial("unix", socket)
		require.NoError(t, err)
		require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
		_, err = conn.Read(make([]byte, 1))
		require.Error(t, err, "the tool's connection is dropped")
		require.NoError(t, conn.Close())
		require.Contains(t, hop.Diagnostic(), "refused to open localhost:3307")
		require.NoError(t, hop.Close())
	})

	requireNothingLeftBehind(t, root)
}

// An SSH host whose key is not in known_hosts is refused, and
// nothing is added to the file.
func TestStack_UnknownHostKey(t *testing.T) {
	state := stacktest.State(t)
	config, err := os.ReadFile(filepath.Join(state, "ssh", "config"))
	require.NoError(t, err)
	dir := t.TempDir()
	knownHosts := filepath.Join(dir, "known_hosts")
	require.NoError(t, os.WriteFile(knownHosts, nil, 0o600))
	stranger := strings.ReplaceAll(string(config), filepath.Join(state, "ssh", "known_hosts"), knownHosts)
	require.NotEqual(t, string(config), stranger)
	configFile := filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(configFile, []byte(stranger), 0o600))

	rt, root := stacktest.Runtime(t), newRoot(t)
	route := stacktest.Remote(t)
	route.ConfigFile = configFile
	_, err = ssh.Open(context.Background(), rt, route, mariaFar, ssh.Options{TempDir: root})
	require.ErrorIs(t, err, ssh.ErrLogin)
	require.ErrorContains(t, err, "Host key verification failed")
	content, err := os.ReadFile(knownHosts)
	require.NoError(t, err)
	require.Empty(t, content, "known_hosts is never written")
	requireNothingLeftBehind(t, root)
}

// startAgent runs ssh-agent holding the stack's key, and returns its
// socket.
func startAgent(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ag-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "agent.sock")
	agent := exec.CommandContext(context.Background(), "ssh-agent", "-D", "-a", socket)
	require.NoError(t, agent.Start())
	t.Cleanup(func() {
		_ = agent.Process.Kill()
		_ = agent.Wait()
	})
	require.Eventually(t, func() bool {
		_, err := os.Stat(socket)
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "ssh-agent did not start")
	add := exec.CommandContext(t.Context(), "ssh-add", filepath.Join(stacktest.State(t), "ssh", "id_ed25519"))
	add.Env = append(os.Environ(), "SSH_AUTH_SOCK="+socket)
	out, err := add.CombinedOutput()
	require.NoError(t, err, string(out))
	return socket
}

// ssh logs in with a key only the agent holds: the ssh config
// names no key file, and there is no ~/.ssh.
func TestStack_ThroughTheAgent(t *testing.T) {
	state := stacktest.State(t)
	configFile := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(configFile, []byte(`Host siphon-remote
  HostName remote
  User tunnel
  UserKnownHostsFile `+filepath.Join(state, "ssh", "known_hosts")+`
  StrictHostKeyChecking yes
`), 0o600))
	// The ssh program finds the home directory from the password file, not
	// from HOME.
	for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
		_, err := os.Stat(filepath.Join("/root/.ssh", name))
		require.True(t, os.IsNotExist(err), "a key in /root/.ssh would make this test prove nothing")
	}

	viaAgent := func(rt *toolkit.Runtime) error {
		route := stacktest.Remote(t)
		route.ConfigFile = configFile
		root := newRoot(t)
		hop, err := ssh.Open(context.Background(), rt, route, mariaFar, ssh.Options{TempDir: root})
		if err == nil {
			var conn net.Conn
			conn, err = hop.Dial(context.Background())
			if err == nil {
				require.Contains(t, mariaGreeting(t, conn), "MariaDB")
			}
			require.NoError(t, hop.Close())
		}
		requireNothingLeftBehind(t, root)
		return err
	}

	// Without the agent there is nothing to log in with.
	rt := stacktest.Runtime(t)
	require.ErrorIs(t, viaAgent(rt), ssh.ErrLogin)
	require.NoError(t, rt.Set("SSH_AUTH_SOCK", startAgent(t)))
	require.NoError(t, viaAgent(rt))
}

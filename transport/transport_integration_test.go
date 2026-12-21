//go:build integration

package transport_test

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
	"github.com/jlrickert/siphon/transport"
	"github.com/stretchr/testify/require"
)

// The stack's hop: remote, an sshd that forwards only to localhost:3306
// (MariaDB) and localhost:5432 (PostgreSQL) on its own loopback, named
// siphon-remote in an ssh config the keys service wrote.

// carriers are the two ways through an SSH host. Everything has to work
// with either.
var carriers = []engine.SSHClient{engine.SSHProgram, engine.SSHBuiltin}

var (
	mariaFar = engine.Address{Host: "localhost", Port: 3306}
	pgFar    = engine.Address{Host: "localhost", Port: 5432}
)

// stackState is where the stack keeps the hop's keys and ssh config.
func stackState(t *testing.T) string {
	t.Helper()
	state := os.Getenv("SIPHON_STACK_STATE")
	if state == "" {
		t.Skip("SIPHON_STACK_STATE is not set: run in the stack's tools container")
	}
	return state
}

// stackRoute is the route to the hop through the given carrier, with the
// stack's own ssh config.
func stackRoute(t *testing.T, client engine.SSHClient) engine.SSHRoute {
	t.Helper()
	return engine.SSHRoute{Host: "siphon-remote", ConfigFile: filepath.Join(stackState(t), "ssh", "config"), Client: client}
}

// newRuntime is a runtime on the machine's files with an environment of its
// own: the PATH, and a home with no ~/.ssh, so nothing but what a test
// names is used to log in.
func newRuntime(t *testing.T) *toolkit.Runtime {
	t.Helper()
	home := t.TempDir()
	rt, err := toolkit.NewTestRuntime("", home, "root")
	require.NoError(t, err)
	require.NoError(t, rt.Set("PATH", os.Getenv("PATH")))
	return rt
}

// newRoot is a directory for the hop's sockets, checked for leftovers:
// a short path, as sockets need.
func newRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "it-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

func open(t *testing.T, rt *toolkit.Runtime, root string, route engine.SSHRoute, far engine.Address) engine.Hop {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hop, err := transport.New(rt, transport.Options{TempDir: root}).Open(ctx, route, far)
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

// Both carriers reach both databases behind the hop: the Go driver's way
// (Dial) and the client tools' (a tool socket, used by the real clients).
func TestStack_EitherCarrier(t *testing.T) {
	for _, client := range carriers {
		t.Run(string(client), func(t *testing.T) {
			rt := newRuntime(t)
			root := newRoot(t)

			t.Run("mariadb", func(t *testing.T) {
				hop := open(t, rt, root, stackRoute(t, client), mariaFar)
				for range 3 {
					conn, err := hop.Dial(context.Background())
					require.NoError(t, err)
					require.Contains(t, mariaGreeting(t, conn), "MariaDB")
					require.NoError(t, conn.Close())
				}

				socket, err := hop.ToolSocket("mysqld.sock")
				require.NoError(t, err)
				cmd := exec.CommandContext(t.Context(), "mariadb", "--no-defaults", "--skip-ssl",
					"--protocol=socket", "--socket="+socket, "-u", "siphon", "-N", "-B", "-e", "SELECT 6*7")
				cmd.Env = append(os.Environ(), "MYSQL_PWD=siphonpass")
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				require.Equal(t, "42", strings.TrimSpace(string(out)))
				require.Empty(t, hop.Diagnostic())
				require.NoError(t, hop.Close())
			})

			t.Run("postgresql", func(t *testing.T) {
				hop := open(t, rt, root, stackRoute(t, client), pgFar)
				conn, err := hop.Dial(context.Background())
				require.NoError(t, err)
				require.Contains(t, []byte("SN"), pgAnswer(t, conn))
				require.NoError(t, conn.Close())

				// PostgreSQL clients find a socket by its name in a
				// directory.
				socket, err := hop.ToolSocket(".s.PGSQL.5432")
				require.NoError(t, err)
				cmd := exec.CommandContext(t.Context(), "psql", "-h", filepath.Dir(socket), "-p", "5432",
					"-U", "siphon", "-d", "shop", "-At", "-c", "SELECT 6*7")
				cmd.Env = append(os.Environ(), "PGPASSWORD=siphonpass", "PGCONNECT_TIMEOUT=10")
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				require.Equal(t, "42", strings.TrimSpace(string(out)))
				require.NoError(t, hop.Close())
			})

			// The hop forwards to two ports; another is refused, in the
			// SSH host's words, both to Dial and through a tool socket.
			t.Run("refused", func(t *testing.T) {
				hop := open(t, rt, root, stackRoute(t, client), engine.Address{Host: "localhost", Port: 3307})
				_, err := hop.Dial(context.Background())
				require.ErrorIs(t, err, transport.ErrRefused)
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
		})
	}
}

// An SSH host whose key is not in known_hosts is refused by both carriers,
// and nothing is added to the file.
func TestStack_UnknownHostKey(t *testing.T) {
	state := stackState(t)
	config, err := os.ReadFile(filepath.Join(state, "ssh", "config"))
	require.NoError(t, err)
	dir := t.TempDir()
	knownHosts := filepath.Join(dir, "known_hosts")
	require.NoError(t, os.WriteFile(knownHosts, nil, 0o600))
	stranger := strings.ReplaceAll(string(config), filepath.Join(state, "ssh", "known_hosts"), knownHosts)
	require.NotEqual(t, string(config), stranger)
	configFile := filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(configFile, []byte(stranger), 0o600))

	want := map[engine.SSHClient][]string{
		engine.SSHProgram: {"Host key verification failed"},
		engine.SSHBuiltin: {"is not known", "SHA256:", "add this line to " + knownHosts, "remote ssh-ed25519 "},
	}
	for _, client := range carriers {
		t.Run(string(client), func(t *testing.T) {
			rt := newRuntime(t)
			root := newRoot(t)
			route := stackRoute(t, client)
			route.ConfigFile = configFile
			_, err := transport.New(rt, transport.Options{TempDir: root}).Open(context.Background(), route, mariaFar)
			require.Error(t, err)
			for _, text := range want[client] {
				require.ErrorContains(t, err, text)
			}
			if client == engine.SSHBuiltin {
				require.ErrorIs(t, err, transport.ErrHostKey)
			}
			content, err := os.ReadFile(knownHosts)
			require.NoError(t, err)
			require.Empty(t, content, "known_hosts is never written")
			requireNothingLeftBehind(t, root)
		})
	}
}

// Auto runs the ssh program, which is installed here. Siphon's own client
// holds an SSH connection and nothing else: no socket and no program until
// a tool socket is asked for.
func TestStack_WhatEachCarrierHolds(t *testing.T) {
	rt := newRuntime(t)

	root := newRoot(t)
	hop := open(t, rt, root, stackRoute(t, engine.SSHAuto), mariaFar)
	conn, err := hop.Dial(context.Background())
	require.NoError(t, err)
	require.Contains(t, mariaGreeting(t, conn), "MariaDB")
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, entries, 1, "the program's control socket")
	require.Equal(t, 1, sshChildren(t), "the master connection")
	require.NoError(t, hop.Close())
	requireNothingLeftBehind(t, root)

	root = newRoot(t)
	hop = open(t, rt, root, stackRoute(t, engine.SSHBuiltin), mariaFar)
	conn, err = hop.Dial(context.Background())
	require.NoError(t, err)
	require.Contains(t, mariaGreeting(t, conn), "MariaDB")
	entries, err = os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.Zero(t, sshChildren(t))
	require.NoError(t, hop.Close())
	requireNothingLeftBehind(t, root)
}

// A host whose ssh configuration says what only the ssh program does is
// reached with the program, and refused by siphon's own client rather than
// reached some other way.
func TestStack_WhatOnlyTheProgramDoes(t *testing.T) {
	state := stackState(t)
	config, err := os.ReadFile(filepath.Join(state, "ssh", "config"))
	require.NoError(t, err)
	// The keys service wrote known_hosts for "remote", which is also the
	// HostName: the alias changes nothing for the program.
	configFile := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(configFile, append(config, "  HostKeyAlias remote\n"...), 0o600))

	rt := newRuntime(t)
	root := newRoot(t)
	for _, client := range []engine.SSHClient{engine.SSHAuto, engine.SSHProgram} {
		route := stackRoute(t, client)
		route.ConfigFile = configFile
		hop := open(t, rt, root, route, mariaFar)
		conn, err := hop.Dial(context.Background())
		require.NoError(t, err, client)
		require.Contains(t, mariaGreeting(t, conn), "MariaDB")
		require.NoError(t, hop.Close())
	}

	route := stackRoute(t, engine.SSHBuiltin)
	route.ConfigFile = configFile
	_, err = transport.New(rt, transport.Options{TempDir: root}).Open(context.Background(), route, mariaFar)
	require.ErrorIs(t, err, transport.ErrNeedsSSHProgram)
	require.ErrorContains(t, err, "HostKeyAlias")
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
	add := exec.CommandContext(t.Context(), "ssh-add", filepath.Join(stackState(t), "ssh", "id_ed25519"))
	add.Env = append(os.Environ(), "SSH_AUTH_SOCK="+socket)
	out, err := add.CombinedOutput()
	require.NoError(t, err, string(out))
	return socket
}

// Both carriers log in with a key only the agent holds: the ssh config
// names no key file, and there is no ~/.ssh.
func TestStack_ThroughTheAgent(t *testing.T) {
	state := stackState(t)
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

	viaAgent := func(t *testing.T, rt *toolkit.Runtime, client engine.SSHClient) error {
		route := stackRoute(t, client)
		route.ConfigFile = configFile
		root := newRoot(t)
		hop, err := transport.New(rt, transport.Options{TempDir: root}).Open(context.Background(), route, mariaFar)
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
	rt := newRuntime(t)
	require.ErrorIs(t, viaAgent(t, rt, engine.SSHBuiltin), transport.ErrSSHLogin)
	require.Error(t, viaAgent(t, rt, engine.SSHProgram))

	require.NoError(t, rt.Set("SSH_AUTH_SOCK", startAgent(t)))
	for _, client := range carriers {
		require.NoError(t, viaAgent(t, rt, client), client)
	}
}

package transport

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/sshtest"
	"github.com/stretchr/testify/require"
)

// sshFixture is a server, a key that may log in to it, a far address it
// forwards to (an echo server), and a runtime whose files say so.
//
// The host is "hop" in two ssh configurations: /keys/config names files as
// the runtime sees them, for siphon's own client, and /keys/config.host as
// the machine does, for the ssh program, which reads files itself.
type sshFixture struct {
	rt       *toolkit.Runtime
	server   *sshtest.Server
	echo     string
	far      engine.Address
	settings SSHSettings
	// root is where the hop makes its socket directories; nothing may be
	// left in it once the hop is closed.
	root string
}

func newSSHFixture(t *testing.T) *sshFixture {
	t.Helper()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	signer, private := sshtest.NewKey(t, "")
	echo := sshtest.StartEcho(t)
	server := sshtest.Start(t, signer.PublicKey(), echo)
	rt.Unset("SSH_AUTH_SOCK")

	require.NoError(t, rt.Mkdir("/keys", 0o700, true))
	require.NoError(t, rt.WriteFile("/keys/id", private, 0o600))
	require.NoError(t, rt.WriteFile("/keys/known_hosts", []byte(server.KnownHostsLine()), 0o600))
	host, port := server.HostPort(t)
	f := &sshFixture{rt: rt, server: server, echo: echo, root: newRoot(t), settings: SSHSettings{
		Alias: "hop", HostName: host, Port: port, User: "tunnel",
		IdentityFiles: []string{"/keys/id"}, IdentitiesOnly: true, KnownHostsFiles: []string{"/keys/known_hosts"},
	}}
	echoHost, echoPort, err := net.SplitHostPort(echo)
	require.NoError(t, err)
	f.far.Host = echoHost
	f.far.Port, err = strconv.Atoi(echoPort)
	require.NoError(t, err)
	f.writeConfigs(t, "/keys/known_hosts")
	return f
}

// writeConfigs writes both ssh configurations, trusting the host keys in
// knownHosts.
func (f *sshFixture) writeConfigs(t *testing.T, knownHosts string) {
	t.Helper()
	host, port := f.server.HostPort(t)
	write := func(file string, path func(string) string) {
		config := fmt.Sprintf(`Host hop
  HostName %s
  Port %d
  User tunnel
  IdentityFile %s
  IdentitiesOnly yes
  UserKnownHostsFile %s
  StrictHostKeyChecking yes
`, host, port, path("/keys/id"), path(knownHosts))
		require.NoError(t, f.rt.WriteFile(file, []byte(config), 0o600))
	}
	write("/keys/config", func(p string) string { return p })
	write("/keys/config.host", func(p string) string {
		hostPath, err := f.rt.HostPath(p)
		require.NoError(t, err)
		return hostPath
	})
}

// route is the route to the fixture's host with the given client.
func (f *sshFixture) route(client engine.SSHClient) engine.SSHRoute {
	config := "/keys/config"
	if client == engine.SSHProgram {
		config = "/keys/config.host"
	}
	return engine.SSHRoute{Host: "hop", ConfigFile: config, Client: client}
}

// newRoot is a short directory for socket directories, removed when the
// test ends: a test's own temporary directory can be too long a path for a
// socket.
func newRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "sx-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

// requireEmpty fails when anything was left in root.
func requireEmpty(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	require.Empty(t, names, "left behind in the socket root")
}

// sshProgram is the ssh program to test the program carrier with; the test
// is skipped where there is none.
func sshProgram(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh program here")
	}
	return path
}

// requireHalfClose sends a message, says that nothing more will be sent,
// and expects the whole answer, then the end of the stream. The far end is
// the echo server, which answers what it read and closes once it reads the
// end. A connection that closed both directions at CloseWrite loses the
// answer and fails this.
func requireHalfClose(t *testing.T, conn net.Conn) {
	t.Helper()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err := conn.Write([]byte("last"))
	require.NoError(t, err)
	half, ok := conn.(interface{ CloseWrite() error })
	require.True(t, ok, "%T cannot half-close", conn)
	require.NoError(t, half.CloseWrite())
	answer, err := io.ReadAll(conn)
	require.NoError(t, err, "the answer is read after the end was sent")
	require.Equal(t, "echo: last", string(answer))
}

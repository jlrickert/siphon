package ssh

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

// sshFixture is a server that lets in a key, a far address it forwards to
// (an echo server), and a runtime whose /keys/config names it "hop".
type sshFixture struct {
	rt     *toolkit.Runtime
	server *sshtest.Server
	far    engine.Address
	route  engine.SSHRoute
	// root is where the hop makes its socket directories; nothing may be
	// left in it once the hop is closed.
	root string
}

func newSSHFixture(t *testing.T) *sshFixture { return newSSHFixtureWith(t, "") }

// newSSHFixtureWith is a fixture whose key needs a passphrase.
func newSSHFixtureWith(t *testing.T, passphrase string) *sshFixture {
	t.Helper()
	rt := sandbox.NewSandbox(t, nil).Runtime()
	signer, private := sshtest.NewKey(t, passphrase)
	echo := sshtest.StartEcho(t)
	server := sshtest.Start(t, signer.PublicKey(), echo)
	rt.Unset("SSH_AUTH_SOCK")

	require.NoError(t, rt.Mkdir("/keys", 0o700, true))
	require.NoError(t, rt.WriteFile("/keys/id", private, 0o600))
	require.NoError(t, rt.WriteFile("/keys/known_hosts", []byte(server.KnownHostsLine()), 0o600))
	// The ssh program reads the files the configuration names itself.
	host := func(path string) string {
		path, err := rt.HostPath(path)
		require.NoError(t, err)
		return path
	}
	name, port := server.HostPort(t)
	require.NoError(t, rt.WriteFile("/keys/config", fmt.Appendf(nil, `Host hop
  HostName %s
  Port %d
  User tunnel
  IdentityFile %s
  IdentitiesOnly yes
  UserKnownHostsFile %s
  StrictHostKeyChecking yes
`, name, port, host("/keys/id"), host("/keys/known_hosts")), 0o600))

	echoHost, echoPort, err := net.SplitHostPort(echo)
	require.NoError(t, err)
	far := engine.Address{Host: echoHost}
	far.Port, err = strconv.Atoi(echoPort)
	require.NoError(t, err)
	return &sshFixture{rt: rt, server: server, far: far, root: newRoot(t), route: engine.SSHRoute{Host: "hop", ConfigFile: "/keys/config"}}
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

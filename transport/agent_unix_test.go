//go:build unix

package transport

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/internal/sshtest"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// Ported from the reference's runner/agent_test.go.

// testAgent is an ssh agent served in the test. ended receives once for
// each connection a client has closed.
type testAgent struct {
	socket string
	ended  chan struct{}
}

// startAgent serves an agent holding keys, on a socket in a short
// directory: the sandbox's would be too long a path for one.
func startAgent(t *testing.T, keys ...ed25519.PrivateKey) *testAgent {
	t.Helper()
	keyring := agent.NewKeyring()
	for _, key := range keys {
		require.NoError(t, keyring.Add(agent.AddedKey{PrivateKey: key}))
	}
	dir, err := os.MkdirTemp("/tmp", "sa-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "agent.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	a := &testAgent{socket: socket, ended: make(chan struct{}, 16)}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				// ServeAgent returns when the client closes its end.
				_ = agent.ServeAgent(keyring, conn)
				_ = conn.Close()
				a.ended <- struct{}{}
			}()
		}
	}()
	return a
}

// requireClosed waits for the client to let go of its connection to the
// agent.
func (a *testAgent) requireClosed(t *testing.T) {
	t.Helper()
	select {
	case <-a.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection to the agent was left open")
	}
}

func agentKey(t *testing.T) (ed25519.PrivateKey, ssh.Signer) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(private)
	require.NoError(t, err)
	return private, signer
}

// agentFixture is a host that accepts the key the agent holds, and a
// runtime with no key files and the agent's socket in SSH_AUTH_SOCK.
func agentFixture(t *testing.T, authorized ssh.PublicKey, keys ...ed25519.PrivateKey) (*toolkit.Runtime, *sshtest.Server, *testAgent, SSHSettings) {
	t.Helper()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	server := sshtest.Start(t, authorized)
	a := startAgent(t, keys...)
	require.NoError(t, rt.Set("SSH_AUTH_SOCK", a.socket))
	require.NoError(t, rt.Mkdir("/keys", 0o700, true))
	require.NoError(t, rt.WriteFile("/keys/known_hosts", []byte(server.KnownHostsLine()), 0o600))
	host, port := server.HostPort(t)
	return rt, server, a, SSHSettings{Alias: "hop", HostName: host, Port: port, User: "tunnel",
		KnownHostsFiles: []string{"/keys/known_hosts"}}
}

func TestDialSSH_Agent(t *testing.T) {
	t.Parallel()

	t.Run("a key only the agent holds", func(t *testing.T) {
		t.Parallel()
		private, signer := agentKey(t)
		rt, _, a, settings := agentFixture(t, signer.PublicKey(), private)

		client, err := dialSSH(context.Background(), rt, settings, sshOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		// The agent signed during the login and is let go of after it,
		// while the SSH connection stays up.
		a.requireClosed(t)
		_, err = client.DialContext(context.Background(), "localhost:9")
		require.ErrorContains(t, err, "administratively prohibited")
	})

	t.Run("the agent signs for an encrypted key file", func(t *testing.T) {
		t.Parallel()
		private, signer := agentKey(t)
		other, otherSigner := agentKey(t)
		rt, server, a, settings := agentFixture(t, signer.PublicKey(), other, private)
		block, err := ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte("secret"))
		require.NoError(t, err)
		require.NoError(t, rt.WriteFile("/keys/id", pem.EncodeToMemory(block), 0o600))
		settings.IdentityFiles = []string{"/keys/id"}
		settings.IdentitiesOnly = true

		// Nobody can be asked for the passphrase, and nobody needs to be.
		client, err := dialSSH(context.Background(), rt, settings, sshOptions{})
		require.NoError(t, err)
		require.NoError(t, client.Close())
		a.requireClosed(t)
		// IdentitiesOnly: the agent's other key was never offered.
		require.NotContains(t, server.Offered(), ssh.FingerprintSHA256(otherSigner.PublicKey()))
		require.Contains(t, server.Offered(), ssh.FingerprintSHA256(signer.PublicKey()))
	})

	t.Run("a login that fails lets go of the agent too", func(t *testing.T) {
		t.Parallel()
		_, authorized := agentKey(t)
		private, _ := agentKey(t)
		rt, _, a, settings := agentFixture(t, authorized.PublicKey(), private)

		_, err := dialSSH(context.Background(), rt, settings, sshOptions{})
		require.ErrorIs(t, err, ErrSSHLogin)
		a.requireClosed(t)
	})
}

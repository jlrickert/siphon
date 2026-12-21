//go:build unix

package transport

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/sshtest"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Ported from the reference's runner/sshclient_test.go.

func (f *sshFixture) dial(t *testing.T) *sshClient {
	t.Helper()
	client, err := dialSSH(context.Background(), f.rt, f.settings, sshOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// openBuiltinHop opens a hop to far with siphon's own client.
func (f *sshFixture) openBuiltinHop(t *testing.T, far engine.Address) engine.Hop {
	t.Helper()
	hop, err := New(f.rt, Options{TempDir: f.root}).Open(context.Background(), f.route(engine.SSHBuiltin), far)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hop.Close() })
	return hop
}

func TestDialSSH_RoundTrip(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	client := f.dial(t)

	conn, err := client.DialContext(context.Background(), f.echo)
	require.NoError(t, err)
	require.Equal(t, "echo: hello", sshtest.RoundTrip(t, conn, "hello"))
	require.Empty(t, client.Diagnostic())

	// Closing the client ends the channels on it. The deadline is set
	// first: a pipe refuses one once its other end has closed.
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, client.Close())
	_, err = conn.Read(make([]byte, 1))
	require.Error(t, err)
	require.NoError(t, client.Close())
}

func TestDialSSH_RefusedDestination(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	client := f.dial(t)

	_, err := client.DialContext(context.Background(), "localhost:9")
	require.ErrorIs(t, err, ErrRefused)
	require.ErrorContains(t, err, "the ssh host refused to open localhost:9")
	require.ErrorContains(t, err, "administratively prohibited")
	require.Contains(t, client.Diagnostic(), "refused to open localhost:9")
}

func TestDialSSH_HostKeys(t *testing.T) {
	t.Parallel()

	t.Run("unknown", func(t *testing.T) {
		t.Parallel()
		f := newSSHFixture(t)
		require.NoError(t, f.rt.WriteFile("/keys/known_hosts", nil, 0o600))
		_, err := dialSSH(context.Background(), f.rt, f.settings, sshOptions{})
		require.ErrorIs(t, err, ErrHostKey)
		require.ErrorContains(t, err, "is not known")
		require.ErrorContains(t, err, ssh.FingerprintSHA256(f.server.HostKey.PublicKey()))
		// The line that would trust it, and where it goes.
		require.ErrorContains(t, err, "add this line to /keys/known_hosts")
		require.ErrorContains(t, err, f.server.KnownHostsLine()[:len(f.server.KnownHostsLine())-1])
		// Nothing was written there.
		content, err := f.rt.ReadFile("/keys/known_hosts")
		require.NoError(t, err)
		require.Empty(t, content)
	})

	t.Run("no known_hosts file at all", func(t *testing.T) {
		t.Parallel()
		f := newSSHFixture(t)
		f.settings.KnownHostsFiles = []string{"/keys/missing"}
		_, err := dialSSH(context.Background(), f.rt, f.settings, sshOptions{})
		require.ErrorIs(t, err, ErrHostKey)
		require.ErrorContains(t, err, "is not known")
		_, err = f.rt.Stat("/keys/missing", false)
		require.Error(t, err, "known_hosts is never written")
	})

	t.Run("changed", func(t *testing.T) {
		t.Parallel()
		f := newSSHFixture(t)
		other, _ := sshtest.NewKey(t, "")
		line := knownhosts.Line([]string{knownhosts.Normalize(f.server.Addr)}, other.PublicKey()) + "\n"
		require.NoError(t, f.rt.WriteFile("/keys/known_hosts", []byte(line), 0o600))
		_, err := dialSSH(context.Background(), f.rt, f.settings, sshOptions{})
		require.ErrorIs(t, err, ErrHostKey)
		require.ErrorContains(t, err, "has changed")
		require.ErrorContains(t, err, ssh.FingerprintSHA256(f.server.HostKey.PublicKey()))
	})
}

func TestDialSSH_Keys(t *testing.T) {
	t.Parallel()

	t.Run("a key the host does not know", func(t *testing.T) {
		t.Parallel()
		f := newSSHFixture(t)
		_, private := sshtest.NewKey(t, "")
		require.NoError(t, f.rt.WriteFile("/keys/id", private, 0o600))
		_, err := dialSSH(context.Background(), f.rt, f.settings, sshOptions{})
		require.ErrorIs(t, err, ErrSSHLogin)
		require.ErrorContains(t, err, "refused every key offered for user tunnel")
	})

	t.Run("an encrypted key and nobody to ask", func(t *testing.T) {
		t.Parallel()
		f := newSSHFixture(t)
		_, private := sshtest.NewKey(t, "secret")
		require.NoError(t, f.rt.WriteFile("/keys/id", private, 0o600))
		_, err := dialSSH(context.Background(), f.rt, f.settings, sshOptions{})
		require.ErrorContains(t, err, "needs a passphrase and nobody can be asked")
	})

	t.Run("an encrypted key and its passphrase", func(t *testing.T) {
		t.Parallel()
		sb := sandbox.NewSandbox(t, nil)
		rt := sb.Runtime()
		rt.Unset("SSH_AUTH_SOCK")
		signer, private := sshtest.NewKey(t, "secret")
		echo := sshtest.StartEcho(t)
		server := sshtest.Start(t, signer.PublicKey(), echo)
		require.NoError(t, rt.Mkdir("/keys", 0o700, true))
		require.NoError(t, rt.WriteFile("/keys/id", private, 0o600))
		require.NoError(t, rt.WriteFile("/keys/known_hosts", []byte(server.KnownHostsLine()), 0o600))
		host, port := server.HostPort(t)
		settings := SSHSettings{Alias: "hop", HostName: host, Port: port, User: "tunnel",
			IdentityFiles: []string{"/keys/id"}, IdentitiesOnly: true, KnownHostsFiles: []string{"/keys/known_hosts"}}

		_, err := dialSSH(context.Background(), rt, settings, sshOptions{Passphrase: func(string) (string, error) { return "wrong", nil }})
		require.ErrorContains(t, err, "wrong passphrase")

		asked := ""
		client, err := dialSSH(context.Background(), rt, settings, sshOptions{Passphrase: func(file string) (string, error) {
			asked = file
			return "secret", nil
		}})
		require.NoError(t, err)
		require.Equal(t, "/keys/id", asked)
		require.NoError(t, client.Close())
	})

	t.Run("a missing key file", func(t *testing.T) {
		t.Parallel()
		f := newSSHFixture(t)
		f.settings.IdentityFiles = []string{"/keys/nope"}
		_, err := dialSSH(context.Background(), f.rt, f.settings, sshOptions{})
		require.ErrorContains(t, err, "/keys/nope cannot be read")
	})
}

// The hop asks for a passphrase only when a person is there to give it.
func TestBuiltin_PassphraseOnlyWhenInteractive(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	signer, private := sshtest.NewKey(t, "secret")
	server := sshtest.Start(t, signer.PublicKey(), f.echo)
	f.server = server
	require.NoError(t, f.rt.WriteFile("/keys/id", private, 0o600))
	require.NoError(t, f.rt.WriteFile("/keys/known_hosts", []byte(server.KnownHostsLine()), 0o600))
	f.writeConfigs(t, "/keys/known_hosts")

	asked := 0
	passphrase := func(string) (string, error) {
		asked++
		return "secret", nil
	}
	_, err := New(f.rt, Options{Passphrase: passphrase, TempDir: f.root}).Open(context.Background(), f.route(engine.SSHBuiltin), f.far)
	require.ErrorContains(t, err, "nobody can be asked")
	require.Zero(t, asked)

	hop, err := New(f.rt, Options{Interactive: true, Passphrase: passphrase, TempDir: f.root}).Open(context.Background(), f.route(engine.SSHBuiltin), f.far)
	require.NoError(t, err)
	require.Equal(t, 1, asked)
	require.NoError(t, hop.Close())
}

func TestDialSSH_StopsWithTheContext(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := dialSSH(ctx, f.rt, f.settings, sshOptions{})
	require.Error(t, err)
}

func TestDialSSH_GivesUpOnAHostThatSaysNothing(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	// A listener that accepts and never speaks.
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = silent.Close() })
	go func() {
		for {
			conn, err := silent.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	host, port, err := net.SplitHostPort(silent.Addr().String())
	require.NoError(t, err)
	f.settings.HostName = host
	f.settings.Port, err = strconv.Atoi(port)
	require.NoError(t, err)

	start := time.Now()
	_, err = dialSSH(context.Background(), f.rt, f.settings, sshOptions{Timeout: 200 * time.Millisecond})
	require.Error(t, err)
	require.Less(t, time.Since(start), 5*time.Second)
}

func TestBuiltin_Hop(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.openBuiltinHop(t, f.far)

	conn, err := hop.Dial(context.Background())
	require.NoError(t, err)
	require.Equal(t, "echo: hello", sshtest.RoundTrip(t, conn, "hello"))
	// Drivers set deadlines; the pipe in front of the channel has them.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	_, err = conn.Read(make([]byte, 1))
	var timeout net.Error
	require.ErrorAs(t, err, &timeout)
	require.True(t, timeout.Timeout())
	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool { return f.server.Channels() == 0 }, 5*time.Second, 10*time.Millisecond)

	// Nothing listens until a tool socket is asked for.
	requireEmpty(t, f.root)

	open, err := hop.Dial(context.Background())
	require.NoError(t, err)
	require.NoError(t, hop.Close())
	require.NoError(t, hop.Close())
	_, err = open.Read(make([]byte, 1))
	require.Error(t, err, "the hop closed what it had handed out")
	_, err = hop.Dial(context.Background())
	require.ErrorIs(t, err, ErrClosed)
	requireEmpty(t, f.root)
}

func TestBuiltin_RefusedDestination(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.openBuiltinHop(t, engine.Address{Host: "localhost", Port: 9})

	_, err := hop.Dial(context.Background())
	require.ErrorIs(t, err, ErrRefused)
	require.ErrorContains(t, err, "administratively prohibited")
	require.Contains(t, hop.Diagnostic(), "refused to open localhost:9")
}

// Ported from the reference's TestRelay.
func TestBuiltin_ToolSocket(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.openBuiltinHop(t, f.far)

	socket, err := hop.ToolSocket("mysql.sock")
	require.NoError(t, err)
	require.Equal(t, "mysql.sock", filepath.Base(socket))

	// Several connections at once, each on its own channel.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			conn, err := net.Dial("unix", socket)
			if err != nil {
				t.Errorf("connect %d: %v", i, err)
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

	_, err = hop.ToolSocket("../escape")
	require.ErrorContains(t, err, "invalid socket name")

	// Closing takes the socket and its directory away.
	open, err := net.Dial("unix", socket)
	require.NoError(t, err)
	require.NoError(t, hop.Close())
	_, err = net.Dial("unix", socket)
	require.Error(t, err)
	require.NoError(t, open.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = open.Read(make([]byte, 1))
	require.Error(t, err)
	requireEmpty(t, f.root)
}

func TestBuiltin_RefusedThroughTheToolSocketIsExplained(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.openBuiltinHop(t, engine.Address{Host: "localhost", Port: 9})
	socket, err := hop.ToolSocket("mysql.sock")
	require.NoError(t, err)

	conn, err := net.Dial("unix", socket)
	require.NoError(t, err)
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Read(make([]byte, 1))
	require.Error(t, err, "the connection is dropped")
	require.Contains(t, hop.Diagnostic(), "refused to open localhost:9")
}

// A connection that is done sending still gets its answer, through Dial
// and through a tool socket alike.
func TestBuiltin_HalfClose(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hop := f.openBuiltinHop(t, f.far)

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

// Each direction of siphon's own client's connection ends on its own, as
// on a socket. The channel here is one end of a socket pair.
func TestChannelConn_EachDirectionEndsOnItsOwn(t *testing.T) {
	t.Parallel()
	ours, theirs, err := socketPair()
	require.NoError(t, err)
	channel, err := net.FileConn(ours)
	require.NoError(t, err)
	_ = ours.Close()
	far, err := net.FileConn(theirs)
	require.NoError(t, err)
	_ = theirs.Close()
	defer func() { _ = far.Close() }()

	conn := newChannelConn(channel)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, far.SetDeadline(time.Now().Add(5*time.Second)))

	// The far end is done sending: Read ends, Write does not.
	_, err = far.Write([]byte("answer"))
	require.NoError(t, err)
	require.NoError(t, far.(*net.UnixConn).CloseWrite())
	got, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Equal(t, "answer", string(got))
	_, err = conn.Write([]byte("still"))
	require.NoError(t, err)
	buffer := make([]byte, 16)
	n, err := io.ReadFull(far, buffer[:5])
	require.NoError(t, err)
	require.Equal(t, "still", string(buffer[:n]))

	// Now this end: the far end reads the end of the stream.
	require.NoError(t, conn.CloseWrite())
	rest, err := io.ReadAll(far)
	require.NoError(t, err)
	require.Empty(t, rest)
	_, err = conn.Write([]byte("more"))
	require.Error(t, err, "nothing is sent after CloseWrite")
}

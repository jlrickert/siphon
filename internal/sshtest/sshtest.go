// Package sshtest is an SSH host for tests, in the test's own process: it
// only forwards, and only to the addresses it permits, as the development
// stack's hop and a broker like it do.
//
// Ported from the reference's internal/sshtest. Added: a count of the
// channels open (Channels) and a way to drop every connection (Close), for
// tests that check nothing is left open and that a dead connection is
// noticed.
package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// NewKey returns a signer and its private key in OpenSSH form, encrypted
// when a passphrase is given.
func NewKey(t testing.TB, passphrase string) (ssh.Signer, []byte) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(private)
	require.NoError(t, err)
	var block *pem.Block
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(private, "")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte(passphrase))
	}
	require.NoError(t, err)
	return signer, pem.EncodeToMemory(block)
}

// Server is a running SSH host.
type Server struct {
	// Addr is where it listens, host:port.
	Addr    string
	HostKey ssh.Signer

	listener  net.Listener
	permitted map[string]bool

	mu       sync.Mutex
	conns    []net.Conn
	offered  []string
	channels int
	closed   bool
}

// Start runs a host that lets in the authorized key and opens channels to
// the permitted addresses. It stops when the test ends.
func Start(t testing.TB, authorized ssh.PublicKey, permitted ...string) *Server {
	t.Helper()
	hostKey, _ := NewKey(t, "")
	server := &Server{HostKey: hostKey, permitted: map[string]bool{}}
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			server.mu.Lock()
			server.offered = append(server.offered, ssh.FingerprintSHA256(key))
			server.mu.Unlock()
			if string(key.Marshal()) == string(authorized.Marshal()) {
				return nil, nil
			}
			return nil, fmt.Errorf("unknown key")
		},
	}
	config.AddHostKey(hostKey)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server.listener = listener
	server.Addr = listener.Addr().String()
	for _, address := range permitted {
		server.permitted[address] = true
	}
	t.Cleanup(server.Close)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			server.mu.Lock()
			if server.closed {
				server.mu.Unlock()
				_ = conn.Close()
				return
			}
			server.conns = append(server.conns, conn)
			server.mu.Unlock()
			go server.serve(conn, config)
		}
	}()
	return server
}

// Close stops listening and drops every connection, as a host that goes
// away does. It is safe to call more than once.
func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	_ = s.listener.Close()
	for _, conn := range s.conns {
		_ = conn.Close()
	}
	s.conns = nil
}

func (s *Server) serve(conn net.Conn, config *ssh.ServerConfig) {
	_, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		_ = conn.Close()
		return
	}
	go ssh.DiscardRequests(requests)
	for request := range channels {
		if request.ChannelType() != "direct-tcpip" {
			_ = request.Reject(ssh.UnknownChannelType, "forwarding only")
			continue
		}
		var target struct {
			Host       string
			Port       uint32
			OriginHost string
			OriginPort uint32
		}
		if err := ssh.Unmarshal(request.ExtraData(), &target); err != nil {
			_ = request.Reject(ssh.ConnectionFailed, "bad request")
			continue
		}
		address := net.JoinHostPort(target.Host, strconv.Itoa(int(target.Port)))
		if !s.permitted[address] {
			_ = request.Reject(ssh.Prohibited, "open failed")
			continue
		}
		upstream, err := net.Dial("tcp", address)
		if err != nil {
			_ = request.Reject(ssh.ConnectionFailed, err.Error())
			continue
		}
		channel, channelRequests, err := request.Accept()
		if err != nil {
			_ = upstream.Close()
			continue
		}
		s.mu.Lock()
		s.channels++
		s.mu.Unlock()
		go ssh.DiscardRequests(channelRequests)
		go func() {
			defer func() {
				s.mu.Lock()
				s.channels--
				s.mu.Unlock()
			}()
			defer func() { _ = channel.Close() }()
			defer func() { _ = upstream.Close() }()
			done := make(chan struct{})
			go func() {
				_, _ = io.Copy(upstream, channel)
				// The client is done sending: pass that on, and let the
				// upstream finish its answer.
				if half, ok := upstream.(interface{ CloseWrite() error }); ok {
					_ = half.CloseWrite()
				}
				close(done)
			}()
			_, _ = io.Copy(channel, upstream)
			_ = channel.CloseWrite()
			<-done
		}()
	}
}

// Channels returns the number of forwarded channels open now.
func (s *Server) Channels() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.channels
}

// HostPort splits the server's address.
func (s *Server) HostPort(t testing.TB) (string, int) {
	t.Helper()
	host, port, err := net.SplitHostPort(s.Addr)
	require.NoError(t, err)
	number, err := strconv.Atoi(port)
	require.NoError(t, err)
	return host, number
}

// KnownHostsLine is the known_hosts line that trusts the server's key.
func (s *Server) KnownHostsLine() string {
	return knownhosts.Line([]string{knownhosts.Normalize(s.Addr)}, s.HostKey.PublicKey()) + "\n"
}

// Offered returns the fingerprints of every key a client has offered, in
// order.
func (s *Server) Offered() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.offered...)
}

// StartEcho listens and answers whatever it reads with "echo: " in front of
// it. It returns the address.
func StartEcho(t testing.TB) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				buffer := make([]byte, 256)
				for {
					n, err := conn.Read(buffer)
					if err != nil {
						return
					}
					if _, err := conn.Write(append([]byte("echo: "), buffer[:n]...)); err != nil {
						return
					}
				}
			}()
		}
	}()
	return listener.Addr().String()
}

// RoundTrip sends a message over conn and returns the answer.
func RoundTrip(t testing.TB, conn net.Conn, message string) string {
	t.Helper()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err := conn.Write([]byte(message))
	require.NoError(t, err)
	buffer := make([]byte, 256)
	n, err := conn.Read(buffer)
	require.NoError(t, err)
	return string(buffer[:n])
}

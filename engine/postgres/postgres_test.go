package postgres

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

// testLink is a link whose connections the test makes.
type testLink struct {
	login engine.Login
	dial  func(ctx context.Context) (net.Conn, error)

	mu    sync.Mutex
	dials int
}

func (l *testLink) Dial(ctx context.Context) (net.Conn, error) {
	l.mu.Lock()
	l.dials++
	l.mu.Unlock()
	return l.dial(ctx)
}
func (l *testLink) Login() engine.Login      { return l.login }
func (l *testLink) Tools() engine.ToolAccess { return engine.ToolAccess{} }
func (l *testLink) Diagnostic() string       { return "" }
func (l *testLink) Close() error             { return nil }

func (l *testLink) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.dials
}

func TestOpen_DialsOnlyThroughTheLink(t *testing.T) {
	t.Parallel()
	link := &testLink{
		login: engine.Login{User: "app", Password: "pw"},
		dial:  func(context.Context) (net.Conn, error) { return nil, errors.New("dialed and refused") },
	}
	_, err := New().Open(context.Background(), link, "shop")
	require.ErrorContains(t, err, "dialed and refused")
	require.Equal(t, 1, link.count())
}

// firstMessages serves ln: each connection's first message is reported by
// its request code (an SSL request, or 196608 for a startup message), and
// the connection is refused TLS and then closed.
func firstMessages(t *testing.T, ln net.Listener) <-chan uint32 {
	t.Helper()
	codes := make(chan uint32, 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				var header [8]byte
				if _, err := io.ReadFull(conn, header[:]); err != nil {
					return
				}
				code := binary.BigEndian.Uint32(header[4:])
				codes <- code
				if code == sslRequestCode {
					_, _ = conn.Write([]byte{'N'})
					_, _ = io.Copy(io.Discard, conn)
				}
			}()
		}
	}()
	return codes
}

const (
	sslRequestCode = 80877103
	startupCode    = 196608
)

func TestOpen_AsksForTLSOnlyOverTCP(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	codes := firstMessages(t, ln)
	tcp := &testLink{
		login: engine.Login{User: "app", Password: "pw"},
		dial: func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", ln.Addr().String())
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = New().Open(ctx, tcp, "shop")
	require.Error(t, err)
	// TLS first, and refused; then again in the clear, on a new connection.
	require.Equal(t, uint32(sslRequestCode), <-codes)
	require.Equal(t, uint32(startupCode), <-codes)
	require.Equal(t, 2, tcp.count())

	// An agent session over TCP all the same: no TLS.
	preauth := &testLink{login: engine.Login{Preauthenticated: true}, dial: tcp.dial}
	_, err = New().Open(ctx, preauth, "shop")
	require.Error(t, err)
	require.Equal(t, uint32(startupCode), <-codes)
	require.Equal(t, 1, preauth.count())
}

func TestOpen_AsksNoTLSOverASocket(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "pg-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, ".s.PGSQL.5432")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	codes := firstMessages(t, ln)
	link := &testLink{
		login: engine.Login{User: "app", Password: "pw"},
		dial: func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = New().Open(ctx, link, "")
	require.Error(t, err)
	require.Equal(t, uint32(startupCode), <-codes)
	require.Equal(t, 1, link.count())
}

func TestConnConfig_TakesNothingFromTheEnvironment(t *testing.T) {
	for name, value := range map[string]string{
		"PGHOST": "elsewhere", "PGPORT": "1", "PGUSER": "intruder", "PGPASSWORD": "not-this",
		"PGDATABASE": "other", "PGSSLMODE": "verify-full", "PGAPPNAME": "x", "PGOPTIONS": "-c search_path=evil",
		"PGPASSFILE": "/nonexistent", "PGTARGETSESSIONATTRS": "read-only", "PGCONNECT_TIMEOUT": "1",
	} {
		t.Setenv(name, value)
	}
	cfg, err := connConfig(engine.Login{User: "app", Password: "pw"}, "shop", false)
	require.NoError(t, err)
	require.Equal(t, "app", cfg.User)
	require.Equal(t, "pw", cfg.Password)
	require.Equal(t, "shop", cfg.Database)
	require.Nil(t, cfg.TLSConfig)
	require.Empty(t, cfg.Fallbacks)
	require.Equal(t, map[string]string{"application_name": "siphon"}, cfg.RuntimeParams)
	require.Zero(t, cfg.ConnectTimeout)
	require.Nil(t, cfg.ValidateConnect)
	addrs, err := cfg.LookupFunc(context.Background(), "db.internal.invalid")
	require.NoError(t, err)
	require.Equal(t, []string{"db.internal.invalid"}, addrs, "a name is never looked up here")

	// The server itself is reached through its postgres database.
	cfg, err = connConfig(engine.Login{User: "app"}, "", true)
	require.NoError(t, err)
	require.Equal(t, "postgres", cfg.Database)
	require.NotNil(t, cfg.TLSConfig)
	require.Len(t, cfg.Fallbacks, 1)
	require.Nil(t, cfg.Fallbacks[0].TLSConfig, "a server without TLS is spoken to in the clear")

	// An agent session: any user, no password, no TLS.
	cfg, err = connConfig(engine.Login{Preauthenticated: true, Password: "ignored"}, "shop", true)
	require.NoError(t, err)
	require.Empty(t, cfg.Password)
	require.NotEmpty(t, cfg.User)
	require.Nil(t, cfg.TLSConfig)
}

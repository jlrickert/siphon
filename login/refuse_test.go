package login

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha1" //nolint:gosec // mysql_native_password is defined with SHA-1
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"filippo.io/edwards25519"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

const secret = "correct horse battery staple"

// recorded is one end of a pipe that keeps everything it reads.
type recorded struct {
	net.Conn
	mu  *sync.Mutex
	got *bytes.Buffer
}

func (r recorded) Read(p []byte) (int, error) {
	n, err := r.Conn.Read(p)
	r.mu.Lock()
	r.got.Write(p[:n])
	r.mu.Unlock()
	return n, err
}

// fakeServer gives a Dialer whose server is play, once for each dial. sent
// waits for every dial's server to finish and returns everything they were
// sent. dialed counts the dials.
func fakeServer(t *testing.T, play func(server net.Conn)) (dial Dialer, sent func() string, dialed func() int) {
	t.Helper()
	var (
		mu      sync.Mutex
		got     = &bytes.Buffer{}
		count   int
		playing sync.WaitGroup
	)
	dial = func(context.Context) (net.Conn, error) {
		mu.Lock()
		count++
		mu.Unlock()
		near, far := net.Pipe()
		playing.Go(func() {
			defer func() { _ = far.Close() }()
			play(recorded{Conn: far, mu: &mu, got: got})
		})
		return near, nil
	}
	return dial, func() string {
			playing.Wait()
			mu.Lock()
			defer mu.Unlock()
			return got.String()
		}, func() int {
			mu.Lock()
			defer mu.Unlock()
			return count
		}
}

// pgServerStartup reads a PostgreSQL client's first message as a server
// without TLS does. It returns the startup message, or nil when the client
// asked for TLS and was told no: pgconn then dials again.
func pgServerStartup(t *testing.T, server net.Conn) *pgproto3.StartupMessage {
	t.Helper()
	var size [4]byte
	if _, err := io.ReadFull(server, size[:]); err != nil {
		return nil
	}
	body := make([]byte, binary.BigEndian.Uint32(size[:])-4)
	if _, err := io.ReadFull(server, body); err != nil {
		return nil
	}
	if binary.BigEndian.Uint32(body) == pgSSLRequest {
		_, _ = server.Write([]byte{'N'})
		return nil
	}
	var startup pgproto3.StartupMessage
	if err := startup.Decode(body); err != nil {
		t.Errorf("startup message: %v", err)
		return nil
	}
	return &startup
}

func server(dial Dialer, database string) Server {
	return Server{Dial: dial, User: "app", Password: []byte(secret), Database: database}
}

// handshake runs h for one client in the background and returns the
// client's end and the handshake's error.
func handshake(t *testing.T, h Handshake, s Server) (client net.Conn, done <-chan error) {
	t.Helper()
	client, proxySide := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	errs := make(chan error, 1)
	go func() {
		conn, err := h(context.Background(), proxySide, s)
		if conn != nil {
			_ = conn.Close()
		}
		_ = proxySide.Close()
		errs <- err
	}()
	return client, errs
}

func pgStartupMessage(t *testing.T, params map[string]string) []byte {
	t.Helper()
	startup, err := (&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersion30, Parameters: params}).Encode(nil)
	require.NoError(t, err)
	return startup
}

// A server that asks for the password itself gets nothing, and the client is
// told the login failed.
func TestPostgres_RefusesACleartextPassword(t *testing.T) {
	t.Parallel()
	dial, sent, _ := fakeServer(t, func(server net.Conn) {
		if pgServerStartup(t, server) == nil {
			return
		}
		// AuthenticationCleartextPassword.
		_, _ = server.Write([]byte{'R', 0, 0, 0, 8, 0, 0, 0, 3})
		_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.Copy(io.Discard, server)
	})

	client, done := handshake(t, Postgres, server(dial, "shop"))
	_, err := client.Write(pgStartupMessage(t, map[string]string{"user": "whoever", "database": "shop"}))
	require.NoError(t, err)

	reply, err := io.ReadAll(client)
	require.NoError(t, err)
	require.NotEmpty(t, reply)
	require.Equal(t, byte('E'), reply[0], "the client gets an error, not a session")

	require.Error(t, <-done)
	require.NotContains(t, sent(), secret)
}

// A PostgreSQL client that names another database than the session's is
// refused before the server is reached.
func TestPostgres_RefusesAnotherDatabase(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ session, asked string }{
		"another database":      {"shop", "billing"},
		"a server session":      {"", "shop"},
		"the server's postgres": {"shop", "postgres"},
	} {
		t.Run(name, func(t *testing.T) {
			dial, _, dialed := fakeServer(t, func(net.Conn) {})
			client, done := handshake(t, Postgres, server(dial, c.session))
			_, err := client.Write(pgStartupMessage(t, map[string]string{"user": "whoever", "database": c.asked}))
			require.NoError(t, err)

			reply, err := io.ReadAll(client)
			require.NoError(t, err)
			require.Equal(t, byte('E'), reply[0])
			require.Contains(t, string(reply), "this session is for the database")
			require.ErrorContains(t, <-done, c.asked)
			require.Zero(t, dialed(), "the server is never dialed")
		})
	}
}

// fakeMariaDB greets as a MariaDB server would, then hands the client's
// answer to answered and asks for mysql_clear_password, which the proxy must
// refuse.
func fakeMariaDB(t *testing.T, offer *greeting, answered func(payload []byte)) (Dialer, func() string) {
	t.Helper()
	dial, sent, _ := fakeServer(t, func(server net.Conn) {
		if err := writePacket(server, 0, offer.forClient(offer.scramble)); err != nil {
			return
		}
		payload, _, err := readPacket(server)
		if err != nil {
			return
		}
		if answered != nil {
			answered(payload)
		}
		_ = writePacket(server, 2, append([]byte{0xfe}, "mysql_clear_password\x00"...))
		_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.Copy(io.Discard, server)
	})
	return dial, sent
}

func mariaOffer() *greeting {
	return &greeting{
		head:     append([]byte{10}, "11.8.0-fake\x00\x01\x00\x00\x00"...),
		caps:     capProtocol41 | capSecureConnection | capPluginAuth | capPluginAuthLenenc | capConnectWithDB | capSSL,
		charset:  45,
		scramble: []byte("01234567890123456789"),
		plugin:   pluginNative,
	}
}

// mariaClient plays a client: it reads the greeting and answers it naming
// database (none when nil), and returns the greeting it saw.
func mariaClient(t *testing.T, client net.Conn, database []byte) *greeting {
	t.Helper()
	payload, _, err := readPacket(client)
	require.NoError(t, err)
	seen, err := parseGreeting(payload)
	require.NoError(t, err)

	caps := seen.caps
	if database == nil {
		caps &^= capConnectWithDB
	}
	reply := &answer{caps: caps, fixed: make([]byte, 32), database: database}
	binary.LittleEndian.PutUint32(reply.fixed, caps)
	require.NoError(t, writePacket(client, 1, reply.forServer("whoever", pluginNative, []byte("client's own proof"))))
	return seen
}

// The same for MariaDB: a switch to mysql_clear_password is refused.
func TestMariaDB_RefusesACleartextPassword(t *testing.T) {
	t.Parallel()
	offer := mariaOffer()
	dial, sent := fakeMariaDB(t, offer, nil)

	client, done := handshake(t, MariaDB, server(dial, "shop"))
	seen := mariaClient(t, client, []byte("shop\x00"))
	require.NotEqual(t, offer.scramble, seen.scramble, "the client never sees the server's challenge")
	require.Zero(t, seen.caps&capSSL, "the socket offers no TLS")

	payload, seq, err := readPacket(client)
	require.NoError(t, err)
	require.Equal(t, byte(2), seq)
	require.Equal(t, byte(0xff), payload[0], "the client gets an error, not a session")
	require.Contains(t, errText(payload), "mysql_clear_password")

	require.ErrorContains(t, <-done, "mysql_clear_password")
	require.NotContains(t, sent(), secret)
}

// The database the server is asked for is the session's, whatever the
// client named, and the user is the real one.
func TestMariaDB_ForcesTheSessionsDatabase(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		session string
		asked   []byte
		want    string // empty: the answer names no database
	}{
		"another database": {"shop", []byte("mysql\x00"), "shop"},
		"no database":      {"shop", nil, "shop"},
		"a server session": {"", []byte("mysql\x00"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			answers := make(chan *answer, 1)
			dial, _ := fakeMariaDB(t, mariaOffer(), func(payload []byte) {
				a, err := parseAnswer(payload)
				require.NoError(t, err)
				answers <- a
			})
			client, done := handshake(t, MariaDB, server(dial, c.session))
			mariaClient(t, client, c.asked)
			_, _, _ = readPacket(client)
			require.ErrorContains(t, <-done, "mysql_clear_password")

			a := <-answers
			if c.want == "" {
				require.Zero(t, a.caps&capConnectWithDB)
				require.Empty(t, a.database)
			} else {
				require.NotZero(t, a.caps&capConnectWithDB)
				require.Equal(t, c.want+"\x00", string(a.database))
			}
		})
	}
}

// A client that asks for TLS on the socket is refused: the bytes after the
// login are copied, and TLS would change their framing.
func TestMariaDB_RefusesAClientThatWantsTLS(t *testing.T) {
	t.Parallel()
	dial, _ := fakeMariaDB(t, mariaOffer(), nil)
	client, done := handshake(t, MariaDB, server(dial, "shop"))
	payload, _, err := readPacket(client)
	require.NoError(t, err)
	seen, err := parseGreeting(payload)
	require.NoError(t, err)
	caps := seen.caps | capSSL
	fixed := make([]byte, 32)
	binary.LittleEndian.PutUint32(fixed, caps)
	require.NoError(t, writePacket(client, 1, (&answer{caps: caps, fixed: fixed}).forServer("whoever", pluginNative, nil)))
	payload, _, err = readPacket(client)
	require.NoError(t, err)
	require.Contains(t, errText(payload), "does not offer")
	require.ErrorContains(t, <-done, "TLS")
}

// Where the server is, and who the proxy is there, is told to whoever runs
// the proxy and not to a client.
func TestHandshakes_AClientIsNotToldWhereTheServerIs(t *testing.T) {
	t.Parallel()
	for name, h := range map[string]Handshake{"mariadb": MariaDB, "postgres": Postgres} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dial := func(context.Context) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("db.internal: refused")}
			}
			client, done := handshake(t, h, server(dial, "shop"))
			if name == "postgres" {
				_, err := client.Write(pgStartupMessage(t, map[string]string{"user": "whoever"}))
				require.NoError(t, err)
			}
			told, err := io.ReadAll(client)
			require.NoError(t, err)
			require.Contains(t, string(told), "could not be reached")
			require.NotContains(t, string(told), "db.internal")
			require.NotContains(t, string(told), "app")
			require.ErrorContains(t, <-done, "db.internal")
		})
	}
}

// What the server refuses with reaches the client as the server said it,
// code and all: a client tells a database that does not exist by it.
func TestMariaDB_TheServersRefusalIsPassedOn(t *testing.T) {
	t.Parallel()
	unknown := append([]byte{0xff, 0x19, 0x04}, "#42000Unknown database 'shop'"...)
	offer := mariaOffer()
	offer.caps &^= capSSL
	for name, play := range map[string]func(net.Conn){
		"at once": func(server net.Conn) { _ = writePacket(server, 0, unknown) },
		"at the login": func(server net.Conn) {
			if writePacket(server, 0, offer.forClient(offer.scramble)) == nil {
				_, _, _ = readPacket(server)
				_ = writePacket(server, 2, unknown)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dial, _, _ := fakeServer(t, play)
			client, done := handshake(t, MariaDB, server(dial, "shop"))
			if name != "at once" {
				mariaClient(t, client, []byte("shop\x00"))
			}
			payload, _, err := readPacket(client)
			require.NoError(t, err)
			require.Equal(t, unknown, payload)
			require.EqualError(t, <-done, "mariadb: Unknown database 'shop'")
		})
	}
}

// The ed25519 proof is an Ed25519 signature that the public key MariaDB
// stores for the password verifies.
func TestEdProof_Verifies(t *testing.T) {
	t.Parallel()
	challenge := bytes.Repeat([]byte{7}, 32)
	proof, err := edProof(challenge, []byte(secret))
	require.NoError(t, err)

	h := sha512.Sum512([]byte(secret))
	scalar, err := edwards25519.NewScalar().SetBytesWithClamping(h[:32])
	require.NoError(t, err)
	public := (&edwards25519.Point{}).ScalarBaseMult(scalar).Bytes()
	require.True(t, ed25519.Verify(public, challenge, proof))
}

// mysql_native_password's proof, against the server's own check:
// SHA1(proof XOR SHA1(challenge + stored)) == stored, where stored is
// SHA1(SHA1(password)).
func sha1Sum(b []byte) []byte {
	s := sha1.Sum(b) //nolint:gosec
	return s[:]
}

func TestNativeProof_Verifies(t *testing.T) {
	t.Parallel()
	challenge := []byte("abcdefghijklmnopqrst")
	proof := nativeProof(challenge, []byte(secret))
	stage1 := sha1Sum([]byte(secret))
	stored := sha1Sum(stage1)
	mask := sha1Sum(append(append([]byte(nil), challenge...), stored...))
	candidate := make([]byte, len(proof))
	for i := range proof {
		candidate[i] = proof[i] ^ mask[i]
	}
	require.Equal(t, stored, sha1Sum(candidate))
	require.Nil(t, nativeProof(challenge, nil))
}

// Serve closes every connection when its context ends, so a session that
// ends takes its clients' connections with it.
func TestServe_EndsEveryConnection(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serverSide := make(chan net.Conn, 1)
	passthrough := func(_ context.Context, client net.Conn, _ Server) (net.Conn, error) {
		near, far := net.Pipe()
		serverSide <- far
		return near, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		Serve(ctx, ln, passthrough, Server{}, nil)
	}()

	c, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	far := <-serverSide
	go func() { _, _ = io.Copy(far, far) }() // an echo server
	_, err = c.Write([]byte("ping"))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(c, buf)
	require.NoError(t, err)
	require.Equal(t, "ping", string(buf))

	cancel()
	<-served
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = c.Read(buf)
	require.ErrorIs(t, err, io.EOF, "the client's connection was closed")
	_, err = net.Dial("tcp", ln.Addr().String())
	require.Error(t, err, "the listener was closed")
}

// flaky is a listener whose Accept fails a few times before it works.
type flaky struct {
	net.Listener
	failures int
}

func (l *flaky) Accept() (net.Conn, error) {
	if l.failures > 0 {
		l.failures--
		return nil, syscall.EMFILE
	}
	return l.Listener.Accept()
}

// A failure to accept that passes does not end the proxy.
func TestServe_GoesOnAfterAFailedAccept(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	reached := make(chan struct{})
	reach := func(context.Context, net.Conn, Server) (net.Conn, error) { close(reached); return nil, errHandled }
	var told []error
	served := make(chan struct{})
	go func() {
		defer close(served)
		Serve(context.Background(), &flaky{Listener: ln, failures: 3}, reach, Server{}, func(err error) { told = append(told, err) })
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	<-reached
	// Closing the listener ends it.
	require.NoError(t, ln.Close())
	<-served
	require.Len(t, told, 3)
	require.ErrorIs(t, told[0], syscall.EMFILE)
}

// A length the client made up is not believed.
func TestParseAnswer_ALengthPastTheEnd(t *testing.T) {
	t.Parallel()
	caps := uint32(capProtocol41 | capPluginAuth | capPluginAuthLenenc)
	head := append(binary.LittleEndian.AppendUint32(nil, caps), make([]byte, 28)...)
	head = append(head, 'x', 0)
	for _, length := range [][]byte{
		{0xfe, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		{0xfe, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f},
		{0xfe, 0, 0, 0, 0, 0, 0, 0, 0x80}, {0xfc, 0xff, 0xff}, {5}, {0xfe, 1},
	} {
		_, err := parseAnswer(append(append([]byte(nil), head...), length...))
		require.ErrorContains(t, err, "not one siphon understands", "%x", length)
	}
}

// Errors of connections that could not be logged in are reported; the
// handshake's own error is never a password.
func TestServe_ReportsFailures(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	errs := make(chan error, 1)
	failing := func(context.Context, net.Conn, Server) (net.Conn, error) { return nil, io.ErrUnexpectedEOF }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Serve(ctx, ln, failing, Server{}, func(err error) { errs <- err })
	c, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	require.ErrorIs(t, <-errs, io.ErrUnexpectedEOF)
}

func TestFor(t *testing.T) {
	t.Parallel()
	for _, kind := range []engine.Kind{engine.MariaDB, engine.PostgreSQL} {
		h, err := For(kind)
		require.NoError(t, err)
		require.NotNil(t, h)
	}
	_, err := For(engine.SQLite)
	require.Error(t, err)
}

package login

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"io"
	"math/big"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"
)

// selfSigned is a server's certificate of its own making, as most
// databases have.
func selfSigned(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "database"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"database"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}
}

// pgTrust answers a startup as a server that trusts the connection: it is
// logged in at once. It hands the startup message to seen.
func pgTrust(server net.Conn, startup *pgproto3.StartupMessage, seen chan<- *pgproto3.StartupMessage) {
	seen <- startup
	var out []byte
	out, _ = (&pgproto3.AuthenticationOk{}).Encode(out)
	out, _ = (&pgproto3.ParameterStatus{Name: "server_version", Value: "19.0"}).Encode(out)
	out, _ = (&pgproto3.BackendKeyData{ProcessID: 7, SecretKey: []byte{1, 2, 3, 4}}).Encode(out)
	out, _ = (&pgproto3.ReadyForQuery{TxStatus: 'I'}).Encode(out)
	if _, err := server.Write(out); err != nil {
		return
	}
	_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
	// pgconn pings a server that was slow to take a write.
	backend := pgproto3.NewBackend(server, server)
	for {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		if _, ok := msg.(*pgproto3.Query); ok {
			backend.Send(&pgproto3.EmptyQueryResponse{})
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if backend.Flush() != nil {
				return
			}
		}
	}
}

// pgLoggedIn plays a PostgreSQL client of protocol 3.0 through a handshake
// and checks that it was logged in.
func pgLoggedIn(t *testing.T, client net.Conn, done <-chan error) {
	t.Helper()
	_, err := client.Write(pgStartupMessage(t, map[string]string{"user": "whoever", "database": "shop", "application_name": "psql"}))
	require.NoError(t, err)
	frontend := pgproto3.NewFrontend(client, client)
	var got []string
	for {
		msg, err := frontend.Receive()
		require.NoError(t, err)
		switch msg := msg.(type) {
		case *pgproto3.AuthenticationOk:
			got = append(got, "ok")
		case *pgproto3.ParameterStatus:
			got = append(got, msg.Name)
		case *pgproto3.BackendKeyData:
			require.Len(t, msg.SecretKey, 4, "a 3.0 client gets a 3.0 cancel key")
			got = append(got, "key")
		case *pgproto3.ReadyForQuery:
			require.Equal(t, []string{"ok", "server_version", "key"}, got)
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("the handshake did not finish")
			}
			return
		default:
			t.Fatalf("the client got %T", msg)
		}
	}
}

// The proxy's own environment and its user's files have no say in how it
// logs in: what the PG* variables set is not taken.
func TestPostgres_IgnoresTheProxysEnvironment(t *testing.T) {
	home := t.TempDir()
	junk := filepath.Join(home, "junk")
	for name, value := range map[string]string{
		"HOME":                 home,
		"PGHOST":               "elsewhere",
		"PGPORT":               "1",
		"PGUSER":               "intruder",
		"PGDATABASE":           "other",
		"PGPASSWORD":           "wrong",
		"PGPASSFILE":           junk,
		"PGAPPNAME":            "intruder",
		"PGCONNECT_TIMEOUT":    "1",
		"PGSSLMODE":            "verify-full",
		"PGSSLCERTMODE":        "require",
		"PGSSLROOTCERT":        junk,
		"PGSSLCERT":            junk,
		"PGSSLKEY":             junk,
		"PGSSLPASSWORD":        "x",
		"PGSSLSNI":             "1",
		"PGSSLNEGOTIATION":     "direct",
		"PGTARGETSESSIONATTRS": "read-write",
		"PGTZ":                 "Mars/Olympus",
		"PGOPTIONS":            "-c search_path=evil",
		"PGMINPROTOCOLVERSION": "3.2",
		"PGMAXPROTOCOLVERSION": "3.2",
		"PGCHANNELBINDING":     "require",
		"PGREQUIREAUTH":        "password",
	} {
		t.Setenv(name, value)
	}

	seen := make(chan *pgproto3.StartupMessage, 1)
	dial, _, dialed := fakeServer(t, func(server net.Conn) {
		if startup := pgServerStartup(t, server); startup != nil {
			pgTrust(server, startup, seen)
		}
	})
	client, done := handshake(t, Postgres, server(dial, "shop"))
	pgLoggedIn(t, client, done)

	startup := <-seen
	require.Equal(t, uint32(pgproto3.ProtocolVersion30), startup.ProtocolVersion)
	require.Equal(t, map[string]string{"user": "app", "database": "shop", "application_name": "psql"}, startup.Parameters)
	require.Equal(t, 2, dialed(), "TLS is asked for first, and the server's no is taken")
}

// A PostgreSQL server that has TLS is spoken to over it, whatever its
// certificate.
func TestPostgres_SpeaksTLSToAServerThatHasIt(t *testing.T) {
	t.Parallel()
	certificate := selfSigned(t)
	seen := make(chan *pgproto3.StartupMessage, 1)
	dial, sent, dialed := fakeServer(t, func(server net.Conn) {
		var request [8]byte
		if _, err := io.ReadFull(server, request[:]); err != nil || binary.BigEndian.Uint32(request[4:]) != pgSSLRequest {
			t.Errorf("the proxy did not ask for TLS first: %v", err)
			return
		}
		if _, err := server.Write([]byte{'S'}); err != nil {
			return
		}
		secured := tls.Server(server, certificate)
		if err := secured.Handshake(); err != nil {
			t.Errorf("TLS: %v", err)
			return
		}
		if startup := pgServerStartup(t, secured); startup != nil {
			pgTrust(secured, startup, seen)
		}
	})
	client, done := handshake(t, Postgres, server(dial, "shop"))
	pgLoggedIn(t, client, done)
	require.Equal(t, "app", (<-seen).Parameters["user"])
	require.Equal(t, 1, dialed())
	require.NotContains(t, sent(), "app\x00", "what follows the SSLRequest is encrypted")
}

// A MariaDB server that offers TLS is logged in to over it: the SSLRequest
// goes first, then the login, one sequence number on.
func TestMariaDB_SpeaksTLSToAServerThatOffersIt(t *testing.T) {
	t.Parallel()
	certificate := selfSigned(t)
	offer := mariaOffer()
	answers := make(chan *answer, 1)
	dial, sent, _ := fakeServer(t, func(server net.Conn) {
		greeting := offer.forClient(offer.scramble)
		at := len(offer.head) + 9
		binary.LittleEndian.PutUint16(greeting[at:], binary.LittleEndian.Uint16(greeting[at:])|capSSL)
		if err := writePacket(server, 0, greeting); err != nil {
			return
		}
		request, seq, err := readPacket(server)
		if err != nil || seq != 1 || len(request) != 32 || binary.LittleEndian.Uint32(request)&capSSL == 0 {
			t.Errorf("the proxy did not ask for TLS first (seq %d, %d bytes): %v", seq, len(request), err)
			return
		}
		secured := tls.Server(server, certificate)
		if err := secured.Handshake(); err != nil {
			t.Errorf("TLS: %v", err)
			return
		}
		payload, seq, err := readPacket(secured)
		if err != nil || seq != 2 {
			t.Errorf("the login came as packet %d: %v", seq, err)
			return
		}
		a, err := parseAnswerFromServer(payload)
		if err != nil {
			t.Errorf("the login: %v", err)
			return
		}
		answers <- a
		if err := writePacket(secured, 3, []byte{0x00, 0, 0, 2, 0, 0, 0}); err != nil {
			return
		}
		_ = secured.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.Copy(io.Discard, secured)
	})

	client, done := handshake(t, MariaDB, server(dial, "shop"))
	seen := mariaClient(t, client, []byte("shop\x00"))
	require.Zero(t, seen.caps&capSSL, "the socket still offers no TLS")
	payload, seq, err := readPacket(client)
	require.NoError(t, err)
	require.Equal(t, byte(2), seq)
	require.Equal(t, byte(0x00), payload[0], "the client is logged in")
	require.NoError(t, <-done)

	a := <-answers
	require.NotZero(t, a.caps&capSSL)
	require.Equal(t, "shop\x00", string(a.database))
	require.NotContains(t, sent(), "shop\x00", "the login is encrypted")
}

// trusting is a TLS config that trusts certificate, for a server called name.
func trusting(t *testing.T, certificate *tls.Config, name string) *tls.Config {
	t.Helper()
	parsed, err := x509.ParseCertificate(certificate.Certificates[0].Certificate[0])
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return &tls.Config{RootCAs: pool, ServerName: name, MinVersion: tls.VersionTLS12}
}

// pgWithTLS plays a PostgreSQL server that answers an SSLRequest with
// TLS, or with a no when certificate is nil. A handshake the proxy gives up
// on is no error of the server's.
func pgWithTLS(t *testing.T, certificate *tls.Config, seen chan<- *pgproto3.StartupMessage) func(net.Conn) {
	return func(server net.Conn) {
		var request [8]byte
		if _, err := io.ReadFull(server, request[:]); err != nil {
			return
		}
		if binary.BigEndian.Uint32(request[4:]) != pgSSLRequest {
			t.Error("something other than an SSLRequest was sent first")
			return
		}
		if certificate == nil {
			_, _ = server.Write([]byte{'N'})
			_, _ = io.Copy(io.Discard, server)
			return
		}
		if _, err := server.Write([]byte{'S'}); err != nil {
			return
		}
		secured := tls.Server(server, certificate)
		if secured.Handshake() != nil {
			return
		}
		if startup := pgServerStartup(t, secured); startup != nil {
			pgTrust(secured, startup, seen)
		}
	}
}

// With TLS set, PostgreSQL is logged in to over a certificate that holds,
// and otherwise not at all: nothing of the login is sent.
func TestPostgres_RequiredTLS(t *testing.T) {
	t.Parallel()
	certificate := selfSigned(t)
	for name, c := range map[string]struct {
		config *tls.Config
		has    *tls.Config
		fails  string
	}{
		"trusted":        {config: trusting(t, certificate, "database"), has: certificate},
		"another name":   {config: trusting(t, certificate, "elsewhere"), has: certificate, fails: "elsewhere"},
		"unknown issuer": {config: trusting(t, selfSigned(t), "database"), has: certificate, fails: "certificate"},
		"none offered":   {config: trusting(t, certificate, "database"), fails: ErrNoTLS.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			seen := make(chan *pgproto3.StartupMessage, 1)
			dial, sent, dialed := fakeServer(t, pgWithTLS(t, c.has, seen))
			s := server(dial, "shop")
			s.TLS = c.config
			client, done := handshake(t, Postgres, s)
			if c.fails == "" {
				pgLoggedIn(t, client, done)
				return
			}
			_, err := client.Write(pgStartupMessage(t, map[string]string{"user": "whoever"}))
			require.NoError(t, err)
			go func() { _, _ = io.Copy(io.Discard, client) }()
			require.ErrorContains(t, <-done, c.fails)
			require.Equal(t, 1, dialed(), "it does not fall back to a connection in the clear")
			require.NotContains(t, sent(), "app\x00")
		})
	}
}

// With Plain set, PostgreSQL is not asked for TLS.
func TestPostgres_Plain(t *testing.T) {
	t.Parallel()
	seen := make(chan *pgproto3.StartupMessage, 1)
	dial, _, dialed := fakeServer(t, func(server net.Conn) {
		if startup := pgServerStartup(t, server); startup != nil {
			pgTrust(server, startup, seen)
		}
	})
	s := server(dial, "shop")
	s.Plain = true
	client, done := handshake(t, Postgres, s)
	pgLoggedIn(t, client, done)
	require.Equal(t, 1, dialed())
}

// A cancel request goes over TLS where TLS is required.
func TestPostgres_CancelOverRequiredTLS(t *testing.T) {
	t.Parallel()
	certificate := selfSigned(t)
	request := binary.BigEndian.AppendUint32(nil, 16)
	for _, v := range []uint32{pgCancelRequest, 7, 0x01020304} {
		request = binary.BigEndian.AppendUint32(request, v)
	}
	got := make(chan []byte, 1)
	dial, sent, _ := fakeServer(t, func(server net.Conn) {
		if _, err := io.ReadFull(server, make([]byte, 8)); err != nil {
			return
		}
		_, _ = server.Write([]byte{'S'})
		b, _ := io.ReadAll(tls.Server(server, certificate))
		got <- b
	})
	s := server(dial, "shop")
	s.TLS = trusting(t, certificate, "database")
	client, done := handshake(t, Postgres, s)
	_, err := client.Write(request)
	require.NoError(t, err)
	require.ErrorIs(t, <-done, errHandled)
	require.Equal(t, request, <-got)
	require.NotContains(t, sent(), string(request))
}

// The same for MariaDB: a certificate that does not hold, or a greeting
// that offers no TLS, ends it before the login is sent, and Plain takes no
// TLS from a server that offers it.
func TestMariaDB_RequiredTLSAndPlain(t *testing.T) {
	t.Parallel()
	certificate := selfSigned(t)
	for name, c := range map[string]struct {
		set    func(*Server)
		offers bool
		fails  string
	}{
		"another name":   {set: func(s *Server) { s.TLS = trusting(t, certificate, "elsewhere") }, offers: true, fails: "elsewhere"},
		"unknown issuer": {set: func(s *Server) { s.TLS = trusting(t, selfSigned(t), "database") }, offers: true, fails: "certificate"},
		"none offered":   {set: func(s *Server) { s.TLS = trusting(t, certificate, "database") }, fails: ErrNoTLS.Error()},
		"plain":          {set: func(s *Server) { s.Plain = true }, offers: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			offer := mariaOffer()
			dial, sent, _ := fakeServer(t, func(server net.Conn) {
				greeting := offer.forClient(offer.scramble)
				if c.offers {
					at := len(offer.head) + 9
					binary.LittleEndian.PutUint16(greeting[at:], binary.LittleEndian.Uint16(greeting[at:])|capSSL)
				}
				if writePacket(server, 0, greeting) != nil {
					return
				}
				payload, _, err := readPacket(server)
				if err != nil {
					return
				}
				if len(payload) == 32 {
					_ = tls.Server(server, certificate).Handshake()
					return
				}
				_ = writePacket(server, 2, []byte{0x00, 0, 0, 2, 0, 0, 0})
				_ = server.SetReadDeadline(time.Now().Add(2 * time.Second))
				_, _ = io.Copy(io.Discard, server)
			})
			s := server(dial, "shop")
			c.set(&s)
			client, done := handshake(t, MariaDB, s)
			if c.offers {
				mariaClient(t, client, []byte("shop\x00"))
			}
			go func() { _, _ = io.Copy(io.Discard, client) }()
			err := <-done
			if c.fails == "" {
				require.NoError(t, err)
				require.Contains(t, sent(), "shop\x00", "the login is in the clear")
				return
			}
			require.ErrorContains(t, err, c.fails)
			require.NotContains(t, sent(), "shop\x00")
		})
	}
}

// parseAnswerFromServer reads the login the proxy sent, which says TLS: the
// proxy's parser refuses that from a client.
func parseAnswerFromServer(p []byte) (*answer, error) {
	caps := binary.LittleEndian.Uint32(p)
	q := append([]byte(nil), p...)
	binary.LittleEndian.PutUint32(q, caps&^capSSL)
	a, err := parseAnswer(q)
	if err != nil {
		return nil, err
	}
	a.caps = caps
	return a, nil
}

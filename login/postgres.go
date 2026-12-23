package login

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

// Request codes a PostgreSQL client may send where a startup message goes.
const (
	pgCancelRequest = 80877102
	pgSSLRequest    = 80877103
	pgGSSENCRequest = 80877104
)

// pgServerDatabase is the database a PostgreSQL session for the server
// itself works in: every server has it, and it holds nothing of anyone's.
const pgServerDatabase = "postgres"

// pgNoTLS is what pgconn says of a server that has no TLS; it has no error
// value for it.
const pgNoTLS = "server refused TLS connection"

// Postgres is the Handshake for PostgreSQL.
//
// The server side is pgconn: it connects, logs in, and its Hijack gives the
// raw connection back with what the server said on the way in. The client
// side is answered by hand: it is told it is logged in and given the
// server's parameters and cancel key.
//
// The session's database is the only one a client may name. One that names
// another is refused before the server is dialed; one that names none gets
// the session's. A session for the server works in its postgres database.
// Replication connections are not passed on.
//
// Unless s says otherwise, the server is asked for TLS first, unverified, and
// spoken to in the clear when it has none, as libpq's sslmode=prefer does; see
// [pgServerConfig].
func Postgres(ctx context.Context, client net.Conn, s Server) (net.Conn, error) {
	startup, err := pgStartup(ctx, client, s)
	if err != nil {
		return nil, err
	}

	database := s.Database
	if database == "" {
		database = pgServerDatabase
	}
	if asked := startup.Parameters["database"]; asked != "" && asked != database {
		err := fmt.Errorf("this session is for the database %q, not %q", database, asked)
		pgSend(client, &pgproto3.ErrorResponse{Severity: "FATAL", Code: "42501", Message: err.Error()})
		return nil, fmt.Errorf("postgres: %w", err)
	}

	wantsNewer := startup.ProtocolVersion > pgproto3.ProtocolVersion30
	config, err := pgServerConfig(s, database, startup.Parameters, wantsNewer)
	if err != nil {
		pgRefuse(client, err)
		return nil, err
	}

	conn, err := pgconn.ConnectConfig(ctx, config)
	if err != nil {
		if s.TLS != nil && strings.Contains(err.Error(), pgNoTLS) {
			err = ErrNoTLS
		}
		pgRefuse(client, err)
		return nil, fmt.Errorf("postgres: logging in: %w", err)
	}
	// pgconn may have left a background read of the server in progress
	// (it starts one when a write is slow); taken over as it is, the conn
	// would lose the server's next reply to that read. SyncConn ends it.
	if err := conn.SyncConn(ctx); err != nil {
		_ = conn.Close(ctx)
		pgRefuse(client, err)
		return nil, fmt.Errorf("postgres: logging in: %w", err)
	}
	server, err := conn.Hijack()
	if err != nil {
		return nil, err
	}

	var out []byte
	add := func(msg pgproto3.BackendMessage) {
		if err == nil {
			out, err = msg.Encode(out)
		}
	}
	// A 4-byte cancel key is protocol 3.0's: the server did not take 3.2.
	if wantsNewer && len(server.SecretKey) == 4 {
		add(&pgproto3.NegotiateProtocolVersion{NewestMinorProtocol: 0})
	}
	add(&pgproto3.AuthenticationOk{})
	for name, value := range server.ParameterStatuses {
		add(&pgproto3.ParameterStatus{Name: name, Value: value})
	}
	add(&pgproto3.BackendKeyData{ProcessID: server.PID, SecretKey: server.SecretKey})
	add(&pgproto3.ReadyForQuery{TxStatus: server.TxStatus})
	if err == nil {
		_, err = client.Write(out)
	}
	if err != nil {
		_ = server.Conn.Close()
		return nil, err
	}
	return server.Conn, nil
}

// pgConnString is what [pgServerConfig] parses. pgconn merges the PG*
// environment and the user's ~/.pgpass and service file into whatever it
// parses, and a key named here is not taken from them. Every key the
// environment can set is named, so a bad value there fails nothing, and
// sslmode=disable and sslcertmode=disable keep pgconn from reading
// certificate files. Each field is set again after parsing all the same.
//
// PGSERVICE is the one thing this cannot hold off: pgconn reads the service
// it names whatever the string says, so one that names no service fails
// every PostgreSQL login with "failed to read service". What the service
// sets is overridden like the rest.
const pgConnString = "host=database port=5432 user=siphon dbname=postgres password='' passfile='' " +
	"sslmode=disable sslcertmode=disable sslkey='' sslcert='' sslrootcert='' sslpassword='' sslsni=0 " +
	"sslnegotiation=postgres connect_timeout=0 target_session_attrs=any channel_binding=prefer " +
	"min_protocol_version=3.0 max_protocol_version=3.0 require_auth=scram-sha-256,none " +
	"application_name='' options='' krbsrvname='' krbspn=''"

// pgServerConfig is how the proxy logs in to s's server: as s's user, with
// its password, to database, with the client's run-time parameters (params,
// less those that say who and where), and in protocol 3.2 when the client
// asked for something newer than 3.0.
//
// Nothing in it comes from the proxy's own environment or its user's files
// (see [pgConnString]): every field pgconn would fill from them is set here.
//
// The TLS is s's. When s says nothing of it, it is tried first and not
// verified, as libpq's sslmode=prefer: the
// server's certificate is taken as it is, and a server that has no TLS is
// spoken to in the clear on a second connection. With TLS, SCRAM binds the
// login to the channel when the server offers SCRAM-SHA-256-PLUS, which a
// man in the middle cannot pass on.
func pgServerConfig(s Server, database string, params map[string]string, wantsNewer bool) (*pgconn.Config, error) {
	config, err := pgconn.ParseConfig(pgConnString)
	if err != nil {
		return nil, fmt.Errorf("postgres: the server's settings: %w", err)
	}
	config.Host, config.Port = "database", 5432
	config.User, config.Password, config.Database = s.User, string(s.Password), database
	config.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return s.Dial(ctx) }
	config.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	required := false
	config.TLSConfig, required = s.tls()
	config.Fallbacks = nil
	if config.TLSConfig != nil && !required {
		config.Fallbacks = []*pgconn.FallbackConfig{{Host: config.Host, Port: config.Port}}
	}
	config.SSLNegotiation = "postgres"
	config.SSLCertMode = "disable"
	config.ChannelBinding = "prefer"
	config.ConnectTimeout = 0
	config.ValidateConnect, config.AfterConnect, config.AfterNetConnect = nil, nil, nil
	config.KerberosSrvName, config.KerberosSpn = "", ""
	config.OAuthTokenProvider = nil
	config.MinProtocolVersion, config.MaxProtocolVersion = "3.0", "3.0"
	if wantsNewer {
		config.MaxProtocolVersion = "3.2"
	}
	// The password is only ever proven, never sent: a server that asks for it
	// in the clear, or by md5, is refused. One that trusts the connection
	// and asks for nothing is taken as it is: nothing is sent to it either.
	config.RequireAuth = "scram-sha-256,none"
	config.RuntimeParams = map[string]string{}
	for name, value := range params {
		switch name {
		case "user", "database", "replication":
		default:
			config.RuntimeParams[name] = value
		}
	}
	return config, nil
}

// pgStartup reads what a client sends first, exactly and no further, until
// it is a startup message. It declines encryption, which a unix socket does
// not need, and passes a cancel request on to the server: the request names
// the server's process and key, which the client got from the proxy. Where
// TLS is required, the request goes over it too.
func pgStartup(ctx context.Context, client net.Conn, s Server) (*pgproto3.StartupMessage, error) {
	for {
		var header [4]byte
		if _, err := io.ReadFull(client, header[:]); err != nil {
			return nil, err
		}
		size := binary.BigEndian.Uint32(header[:])
		if size < 8 || size > 10_000 {
			return nil, fmt.Errorf("postgres: startup message of %d bytes", size)
		}
		body := make([]byte, size-4)
		if _, err := io.ReadFull(client, body); err != nil {
			return nil, err
		}
		switch binary.BigEndian.Uint32(body) {
		case pgSSLRequest, pgGSSENCRequest:
			if _, err := client.Write([]byte{'N'}); err != nil {
				return nil, err
			}
		case pgCancelRequest:
			if err := pgCancel(ctx, s, append(header[:], body...)); err != nil {
				return nil, err
			}
			return nil, errHandled
		default:
			var startup pgproto3.StartupMessage
			if err := startup.Decode(body); err != nil {
				return nil, fmt.Errorf("postgres: %w", err)
			}
			return &startup, nil
		}
	}
}

// pgCancel sends a cancel request to the server, on a connection of its own.
func pgCancel(ctx context.Context, s Server, request []byte) error {
	server, err := s.Dial(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = server.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = server.SetDeadline(deadline)
	}
	if config, required := s.tls(); required {
		ask := binary.BigEndian.AppendUint32(nil, 8)
		if _, err := server.Write(binary.BigEndian.AppendUint32(ask, pgSSLRequest)); err != nil {
			return err
		}
		var reply [1]byte
		if _, err := io.ReadFull(server, reply[:]); err != nil {
			return err
		}
		if reply[0] != 'S' {
			return fmt.Errorf("postgres: %w", ErrNoTLS)
		}
		secured := tls.Client(server, config)
		if err := secured.HandshakeContext(ctx); err != nil {
			return fmt.Errorf("postgres: TLS to the server: %w", err)
		}
		server = secured
	}
	_, err = server.Write(request)
	return err
}

// pgRefuse tells the client why it has no session, in the server's words
// when the server gave any.
func pgRefuse(client net.Conn, cause error) {
	msg := &pgproto3.ErrorResponse{Severity: "FATAL", Code: "08006", Message: cause.Error()}
	var pgErr *pgconn.PgError
	if errors.As(cause, &pgErr) {
		msg.Severity, msg.Code, msg.Message = pgErr.Severity, pgErr.Code, pgErr.Message
	}
	pgSend(client, msg)
}

func pgSend(client net.Conn, msg pgproto3.BackendMessage) {
	if out, err := msg.Encode(nil); err == nil {
		_, _ = client.Write(out)
	}
}

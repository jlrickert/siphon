package login

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"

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
func Postgres(ctx context.Context, client net.Conn, s Server) (net.Conn, error) {
	startup, err := pgStartup(ctx, client, s.Dial)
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

	// Built from a connection string so nothing comes from the proxy's own
	// environment or its user's files.
	config, err := pgconn.ParseConfig("host=database port=5432 sslmode=disable")
	if err != nil {
		return nil, err
	}
	config.User, config.Password, config.Database = s.User, string(s.Password), database
	config.Fallbacks = nil
	config.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return s.Dial(ctx) }
	config.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	// The password is only ever proven, never sent: a server that asks for it
	// in the clear, or by md5, is refused. One that trusts the connection
	// and asks for nothing is taken as it is: nothing is sent to it either.
	config.RequireAuth = "scram-sha-256,none"
	config.RuntimeParams = map[string]string{}
	for name, value := range startup.Parameters {
		switch name {
		case "user", "database", "replication":
		default:
			config.RuntimeParams[name] = value
		}
	}
	wantsNewer := startup.ProtocolVersion > pgproto3.ProtocolVersion30
	if wantsNewer {
		config.MaxProtocolVersion = "3.2"
	}

	conn, err := pgconn.ConnectConfig(ctx, config)
	if err != nil {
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

// pgStartup reads what a client sends first, exactly and no further, until
// it is a startup message. It declines encryption, which a unix socket does
// not need, and passes a cancel request on to the server: the request names
// the server's process and key, which the client got from the proxy.
func pgStartup(ctx context.Context, client net.Conn, dial Dialer) (*pgproto3.StartupMessage, error) {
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
			server, err := dial(ctx)
			if err != nil {
				return nil, err
			}
			_, err = server.Write(append(header[:], body...))
			_ = server.Close()
			if err != nil {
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

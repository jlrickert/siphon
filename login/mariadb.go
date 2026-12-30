package login

import (
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // mysql_native_password is defined with SHA-1
	"crypto/sha512"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"

	"filippo.io/edwards25519"
)

// MariaDB is the Handshake for MariaDB.
//
// The server's greeting goes to the client with a scramble of the proxy's
// own, so what the client answers proves nothing and is thrown away. The
// client's answer goes to the server with the real user and a proof made
// from the real password in place of the client's. Everything else in both
// packets is passed through, so client and server agree on capabilities,
// character set and attributes as if they had talked directly.
//
// The database in the login is forced to the session's, whatever the client
// named; a session for the server names none. That is all the proxy can
// hold a client to: after the login it copies bytes, so a later USE of
// another database is the server's grants' business, as it would be for a
// client that logged in itself.
//
// The greeting offers no TLS and no compression, so the bytes after the
// login keep the framing the proxy copies: MariaDB's tools must be given
// --skip-ssl, or they refuse a server that does not offer TLS.
//
// Unless s says otherwise, the proxy speaks TLS to the server whenever its
// greeting offers it, before anything of the login is sent; the server's
// certificate is not verified ([serverTLS]). A server that offers none is
// spoken to in the clear. Compression to the server, when s asks for it and
// the greeting offers it, begins after the login ([compressed]).
func MariaDB(ctx context.Context, client net.Conn, s Server) (net.Conn, error) {
	raw, err := s.Dial(ctx)
	if err != nil {
		_ = writePacket(client, 0, errPacket(err))
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = raw.SetDeadline(deadline)
	}
	// A server that says nothing holds the login only until ctx ends.
	stopWatching := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stopWatching()

	l := &mariaLogin{s: s, client: client, server: raw}
	welcome, err := l.run(ctx)
	if err == nil && !stopWatching() {
		err = ctx.Err()
	}
	if err == nil {
		// The client is waiting for packet 2 whatever the server and the
		// proxy exchanged.
		err = writePacket(client, 2, welcome)
	}
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	if l.compress {
		return newCompressed(l.server), nil
	}
	return l.server, nil
}

// mariaLogin is one login under way.
type mariaLogin struct {
	s        Server
	client   net.Conn
	server   net.Conn // over TLS once that is spoken
	seq      byte     // of the next packet to the server
	compress bool     // what follows the login is compressed
}

// run logs in, and returns the server's OK, which the client was not sent
// yet. On an error the client was told.
func (l *mariaLogin) run(ctx context.Context) (welcome []byte, err error) {
	greeting, err := l.greeting()
	if err != nil {
		return nil, l.refuse(0, err)
	}
	config, required := l.s.tls()
	if greeting.caps&capSSL == 0 {
		if required {
			return nil, l.refuse(0, ErrNoTLS)
		}
		config = nil
	}
	answer, err := l.answer(greeting)
	if err != nil {
		return nil, l.refuse(2, err)
	}
	l.compress = l.s.Compress && greeting.caps&capCompress != 0
	if l.compress {
		answer.setCaps(answer.caps | capCompress)
	}
	proof, err := prove(greeting.plugin, greeting.scramble, l.s.Password)
	if err != nil {
		return nil, l.refuse(2, err)
	}
	l.seq = 1
	if config != nil {
		if err := l.secure(ctx, answer, config); err != nil {
			return nil, l.refuse(2, err)
		}
	}
	if err := l.send(answer.forServer(l.s.User, greeting.plugin, proof)); err != nil {
		return nil, l.refuse(2, err)
	}
	if welcome, err = l.verdict(); err != nil {
		return nil, l.refuse(2, err)
	}
	return welcome, nil
}

// send writes the login's next packet to the server, which answers each
// with one of its own.
func (l *mariaLogin) send(payload []byte) error {
	seq := l.seq
	l.seq += 2
	return writePacket(l.server, seq, payload)
}

// greeting reads what the server says first.
func (l *mariaLogin) greeting() (*greeting, error) {
	payload, _, err := readPacket(l.server)
	if err != nil {
		return nil, fmt.Errorf("reading the server's greeting: %w", err)
	}
	if len(payload) > 0 && payload[0] == 0xff {
		// It refused the connection outright (too many, host blocked).
		return nil, serverError(payload)
	}
	return parseGreeting(payload)
}

// answer greets the client in the server's place, with a scramble of the
// proxy's own, and reads what it answers, made to name the session's
// database.
func (l *mariaLogin) answer(g *greeting) (*answer, error) {
	if strings.ContainsRune(l.s.Database, 0) {
		return nil, refusal("a database name cannot hold a NUL")
	}
	scramble := make([]byte, 20)
	if _, err := rand.Read(scramble); err != nil {
		return nil, err
	}
	for i := range scramble {
		// A scramble is text to some clients: no NUL in it.
		scramble[i] = scramble[i]%94 + 33
	}
	if err := writePacket(l.client, 0, g.forClient(scramble)); err != nil {
		return nil, err
	}
	payload, seq, err := readPacket(l.client)
	if err != nil {
		return nil, fmt.Errorf("reading the client's answer: %w", err)
	}
	if seq != 1 {
		return nil, refusal(fmt.Sprintf("the client answered out of sequence (%d)", seq))
	}
	a, err := parseAnswer(payload)
	if err != nil {
		return nil, err
	}
	a.useDatabase(l.s.Database)
	return a, nil
}

// secure goes on with the server over TLS. It is asked for with the first
// 32 bytes of the answer (an SSLRequest).
func (l *mariaLogin) secure(ctx context.Context, a *answer, config *tls.Config) error {
	a.setCaps(a.caps | capSSL)
	if err := writePacket(l.server, l.seq, a.fixed); err != nil {
		return err
	}
	l.seq++
	secured := tls.Client(l.server, config)
	if err := secured.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("TLS to the server: %w", err)
	}
	l.server = secured
	return nil
}

// verdict answers what the server still asks, and returns its OK.
func (l *mariaLogin) verdict() ([]byte, error) {
	for {
		payload, _, err := readPacket(l.server)
		if err != nil {
			return nil, fmt.Errorf("reading the server's verdict: %w", err)
		}
		if len(payload) == 0 {
			return nil, errors.New("empty packet during login")
		}
		switch payload[0] {
		case 0x00:
			return payload, nil
		case 0xff:
			return nil, serverError(payload)
		case 0xfe: // another login method
			plugin, challenge, err := parseSwitch(payload)
			if err != nil {
				return nil, err
			}
			proof, err := prove(plugin, challenge, l.s.Password)
			if err != nil {
				return nil, err
			}
			if err := l.send(proof); err != nil {
				return nil, err
			}
		default:
			return nil, refusal(fmt.Sprintf("login step 0x%02x is not one siphon speaks", payload[0]))
		}
	}
}

// refuse tells the client, which waits for packet seq, that the login
// failed, and returns the cause.
func (l *mariaLogin) refuse(seq byte, cause error) error {
	_ = writePacket(l.client, seq, errPacket(cause))
	return cause
}

// serverError is an error packet of the server's. Its text is the message.
type serverError []byte

func (e serverError) Error() string { return errText(e) }

// errPacket is what the client is told of cause: the server's own error
// packet, code and all, or ER_ACCESS_DENIED_ERROR, SQL state 28000.
func errPacket(cause error) []byte {
	var refused serverError
	if errors.As(cause, &refused) {
		return refused
	}
	return append([]byte{0xff, 0x15, 0x04, '#', '2', '8', '0', '0', '0'}, clientText(cause)...)
}

// prove answers a server's challenge for one login method. A method that
// would send the password itself is refused: the proxy proves it knows the
// password and never hands it to a server.
func prove(plugin string, challenge, password []byte) ([]byte, error) {
	switch plugin {
	case pluginNative:
		if len(challenge) < 20 {
			return nil, refusal(fmt.Sprintf("%s challenge of %d bytes", plugin, len(challenge)))
		}
		return nativeProof(challenge[:20], password), nil
	case pluginEd:
		if len(challenge) < 32 {
			return nil, refusal(fmt.Sprintf("%s challenge of %d bytes", plugin, len(challenge)))
		}
		return edProof(challenge[:32], password)
	default:
		return nil, refusal(fmt.Sprintf("the server asks for the login method %q, which siphon does not speak", plugin))
	}
}

// nativeProof is SHA1(password) XOR SHA1(challenge + SHA1(SHA1(password))).
func nativeProof(challenge, password []byte) []byte {
	if len(password) == 0 {
		return nil
	}
	stage1 := sha1.Sum(password)  //nolint:gosec
	stage2 := sha1.Sum(stage1[:]) //nolint:gosec
	h := sha1.New()               //nolint:gosec
	h.Write(challenge)
	h.Write(stage2[:])
	mask := h.Sum(nil)
	for i := range mask {
		mask[i] ^= stage1[i]
	}
	return mask
}

// edProof signs the challenge the way MariaDB's ed25519 plugin expects: an
// Ed25519 signature whose secret is SHA-512 of the password itself.
func edProof(challenge, password []byte) ([]byte, error) {
	h := sha512.Sum512(password)
	secret, err := edwards25519.NewScalar().SetBytesWithClamping(h[:32])
	if err != nil {
		return nil, err
	}
	public := (&edwards25519.Point{}).ScalarBaseMult(secret)

	digest := sha512.New()
	digest.Write(h[32:])
	digest.Write(challenge)
	nonce, err := edwards25519.NewScalar().SetUniformBytes(digest.Sum(nil))
	if err != nil {
		return nil, err
	}
	commitment := (&edwards25519.Point{}).ScalarBaseMult(nonce)

	digest.Reset()
	digest.Write(commitment.Bytes())
	digest.Write(public.Bytes())
	digest.Write(challenge)
	hram, err := edwards25519.NewScalar().SetUniformBytes(digest.Sum(nil))
	if err != nil {
		return nil, err
	}
	response := edwards25519.NewScalar().MultiplyAdd(hram, secret, nonce)
	return append(commitment.Bytes(), response.Bytes()...), nil
}

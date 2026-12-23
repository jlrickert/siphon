package login

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // mysql_native_password is defined with SHA-1
	"crypto/sha512"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"filippo.io/edwards25519"
)

// Capability flags of the MariaDB protocol that the handshake reads.
const (
	capLongPassword     = 1 << 0 // clear on a MariaDB server: its extended capabilities follow
	capConnectWithDB    = 1 << 3
	capCompress         = 1 << 5
	capProtocol41       = 1 << 9
	capSSL              = 1 << 11
	capSecureConnection = 1 << 15
	capPluginAuth       = 1 << 19
	capConnectAttrs     = 1 << 20
	capPluginAuthLenenc = 1 << 21
	capZstdCompression  = 1 << 26
)

// What the proxy takes away from a server's offer before a client sees it:
// the bytes that follow the login are copied, not understood, so nothing may
// change their framing. TLS and compression to the server are the proxy's
// own, under the copied bytes.
const capNotOffered = capSSL | capCompress | capZstdCompression

const (
	pluginNative = "mysql_native_password"
	pluginEd     = "client_ed25519"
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
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = raw.SetDeadline(deadline)
	}
	// A server that says nothing holds the login only until ctx ends.
	stopWatching := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stopWatching()
	ok := false
	defer func() {
		if !ok {
			_ = raw.Close()
		}
	}()
	server := raw

	payload, _, err := readPacket(server)
	if err != nil {
		return nil, fmt.Errorf("mariadb: reading the server's greeting: %w", err)
	}
	if len(payload) > 0 && payload[0] == 0xff {
		// The server refused the connection outright (too many, host blocked).
		_ = writePacket(client, 0, payload)
		return nil, fmt.Errorf("mariadb: %s", errText(payload))
	}
	greeting, err := parseGreeting(payload)
	if err != nil {
		return nil, err
	}

	config, required := s.tls()
	if offered := greeting.caps&capSSL != 0; !offered && required {
		_ = writePacket(client, 0, errPacket(ErrNoTLS))
		return nil, fmt.Errorf("mariadb: %w", ErrNoTLS)
	} else if !offered {
		config = nil
	}

	fake := make([]byte, 20)
	if _, err := rand.Read(fake); err != nil {
		return nil, err
	}
	for i := range fake {
		// A scramble is text to some clients: no NUL in it.
		fake[i] = fake[i]%94 + 33
	}
	if err := writePacket(client, 0, greeting.forClient(fake)); err != nil {
		return nil, err
	}

	payload, seq, err := readPacket(client)
	if err != nil {
		return nil, fmt.Errorf("mariadb: reading the client's answer: %w", err)
	}
	if seq != 1 {
		return nil, fmt.Errorf("mariadb: client answered out of sequence (%d)", seq)
	}
	answer, err := parseAnswer(payload)
	if err != nil {
		return nil, err
	}

	if strings.ContainsRune(s.Database, 0) {
		return nil, refuse(client, errors.New("mariadb: a database name cannot hold a NUL"))
	}
	answer.useDatabase(s.Database)
	compress := s.Compress && greeting.caps&capCompress != 0
	if compress {
		answer.caps |= capCompress
		binary.LittleEndian.PutUint32(answer.fixed, answer.caps)
	}

	proof, err := prove(greeting.plugin, greeting.scramble, s.Password)
	if err != nil {
		return nil, refuse(client, err)
	}
	seq = 1
	if config != nil {
		// SSLRequest: the answer's first 32 bytes, saying TLS follows.
		answer.caps |= capSSL
		binary.LittleEndian.PutUint32(answer.fixed, answer.caps)
		if err := writePacket(server, seq, answer.fixed); err != nil {
			return nil, err
		}
		secured := tls.Client(raw, config)
		if err := secured.HandshakeContext(ctx); err != nil {
			return nil, refuse(client, fmt.Errorf("mariadb: TLS to the server: %w", err))
		}
		server = secured
		seq++
	}
	if err := writePacket(server, seq, answer.forServer(s.User, greeting.plugin, proof)); err != nil {
		return nil, err
	}

	next := seq + 2
	for {
		payload, _, err := readPacket(server)
		if err != nil {
			return nil, fmt.Errorf("mariadb: reading the server's verdict: %w", err)
		}
		if len(payload) == 0 {
			return nil, errors.New("mariadb: empty packet during login")
		}
		switch payload[0] {
		case 0x00:
			// Logged in. The client is waiting for packet 2 whatever the
			// server and the proxy exchanged.
			if !stopWatching() {
				return nil, ctx.Err()
			}
			if err := writePacket(client, 2, payload); err != nil {
				return nil, err
			}
			ok = true
			if compress {
				return newCompressed(server), nil
			}
			return server, nil
		case 0xff:
			_ = writePacket(client, 2, payload)
			return nil, fmt.Errorf("mariadb: %s", errText(payload))
		case 0xfe:
			plugin, data, err := parseSwitch(payload)
			if err != nil {
				return nil, refuse(client, err)
			}
			proof, err := prove(plugin, data, s.Password)
			if err != nil {
				return nil, refuse(client, err)
			}
			if err := writePacket(server, next, proof); err != nil {
				return nil, err
			}
			next += 2
		default:
			return nil, refuse(client, fmt.Errorf("mariadb: login step 0x%02x is not one siphon speaks", payload[0]))
		}
	}
}

// refuse tells the client the login failed, without the server's help, and
// returns the cause.
func refuse(client net.Conn, cause error) error {
	_ = writePacket(client, 2, errPacket(cause))
	return cause
}

// errPacket is ER_ACCESS_DENIED_ERROR, SQL state 28000, saying cause.
func errPacket(cause error) []byte {
	return append([]byte{0xff, 0x15, 0x04, '#', '2', '8', '0', '0', '0'}, cause.Error()...)
}

// prove answers a server's challenge for one login method. A method that
// would send the password itself is refused: the proxy proves it knows the
// password and never hands it to a server.
func prove(plugin string, challenge, password []byte) ([]byte, error) {
	switch plugin {
	case pluginNative:
		if len(challenge) < 20 {
			return nil, fmt.Errorf("mariadb: %s challenge of %d bytes", plugin, len(challenge))
		}
		return nativeProof(challenge[:20], password), nil
	case pluginEd:
		if len(challenge) < 32 {
			return nil, fmt.Errorf("mariadb: %s challenge of %d bytes", plugin, len(challenge))
		}
		return edProof(challenge[:32], password)
	default:
		return nil, fmt.Errorf("mariadb: the server asks for the login method %q, which siphon does not speak", plugin)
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

// greeting is a server's first packet (protocol 10), kept as the bytes around
// the three things the proxy changes.
type greeting struct {
	head     []byte // protocol version, server version, connection id
	caps     uint32
	charset  byte
	status   [2]byte
	extended [10]byte // six reserved bytes, then MariaDB's extended capabilities
	scramble []byte
	plugin   string
}

func parseGreeting(p []byte) (*greeting, error) {
	bad := errors.New("mariadb: the server's greeting is not one siphon understands")
	if len(p) < 1 || p[0] != 10 {
		return nil, bad
	}
	end := bytes.IndexByte(p[1:], 0)
	if end < 0 {
		return nil, bad
	}
	at := 1 + end + 1 + 4 // version, its NUL, connection id
	// scramble part 1 (8), filler, capabilities low (2), character set,
	// status (2), capabilities high (2), scramble length, 10 more bytes.
	if len(p) < at+8+1+2+1+2+2+1+10 {
		return nil, bad
	}
	g := &greeting{head: append([]byte(nil), p[:at]...)}
	g.scramble = append(g.scramble, p[at:at+8]...)
	at += 9
	g.caps = uint32(binary.LittleEndian.Uint16(p[at:]))
	g.charset = p[at+2]
	copy(g.status[:], p[at+3:at+5])
	g.caps |= uint32(binary.LittleEndian.Uint16(p[at+5:])) << 16
	scrambleLen := int(p[at+7])
	copy(g.extended[:], p[at+8:at+18])
	at += 18
	if g.caps&capProtocol41 == 0 || g.caps&capSecureConnection == 0 || g.caps&capPluginAuth == 0 {
		return nil, errors.New("mariadb: the server is too old for siphon to log in to")
	}
	rest := max(13, scrambleLen-8)
	if len(p) < at+rest {
		return nil, bad
	}
	g.scramble = append(g.scramble, bytes.TrimRight(p[at:at+rest], "\x00")...)
	at += rest
	name := p[at:]
	if i := bytes.IndexByte(name, 0); i >= 0 {
		name = name[:i]
	}
	g.plugin = string(name)
	return g, nil
}

// forClient is the greeting with the proxy's scramble, the native login
// method, and without what the proxy cannot carry.
func (g *greeting) forClient(scramble []byte) []byte {
	caps := g.caps &^ capNotOffered
	p := append([]byte(nil), g.head...)
	p = append(p, scramble[:8]...)
	p = append(p, 0)
	p = binary.LittleEndian.AppendUint16(p, uint16(caps))
	p = append(p, g.charset, g.status[0], g.status[1])
	p = binary.LittleEndian.AppendUint16(p, uint16(caps>>16))
	p = append(p, byte(len(scramble)+1))
	p = append(p, g.extended[:]...)
	p = append(p, scramble[8:]...)
	p = append(p, 0)
	p = append(p, pluginNative...)
	return append(p, 0)
}

// answer is a client's reply to the greeting (HandshakeResponse41).
type answer struct {
	caps     uint32
	fixed    []byte // capabilities, packet size, character set, filler: 32 bytes
	database []byte // with its NUL, when the client named one
	tail     []byte // connection attributes and whatever follows
}

func parseAnswer(p []byte) (*answer, error) {
	bad := errors.New("mariadb: the client's answer is not one siphon understands")
	if len(p) < 32 {
		return nil, bad
	}
	a := &answer{caps: binary.LittleEndian.Uint32(p), fixed: append([]byte(nil), p[:32]...)}
	if a.caps&capProtocol41 == 0 || a.caps&capPluginAuth == 0 {
		return nil, errors.New("mariadb: the client is too old for siphon")
	}
	if a.caps&capNotOffered != 0 {
		return nil, errors.New("mariadb: the client asked for TLS or compression, which the socket does not offer")
	}
	at := 32
	skipText := func() bool {
		i := bytes.IndexByte(p[at:], 0)
		if i < 0 {
			return false
		}
		at += i + 1
		return true
	}
	if !skipText() { // the user name the client gave: not used
		return nil, bad
	}
	switch { // the client's proof, made from the proxy's scramble: not used
	case a.caps&capPluginAuthLenenc != 0:
		n, size, ok := lenenc(p[at:])
		if !ok || len(p) < at+size+int(n) {
			return nil, bad
		}
		at += size + int(n)
	case a.caps&capSecureConnection != 0:
		if len(p) < at+1 || len(p) < at+1+int(p[at]) {
			return nil, bad
		}
		at += 1 + int(p[at])
	default:
		if !skipText() {
			return nil, bad
		}
	}
	if a.caps&capConnectWithDB != 0 {
		start := at
		if !skipText() {
			return nil, bad
		}
		a.database = append([]byte(nil), p[start:at]...)
	}
	if !skipText() { // the login method the client used: not used
		return nil, bad
	}
	a.tail = append([]byte(nil), p[at:]...)
	return a, nil
}

// useDatabase makes the answer name database, or none when it is empty,
// whatever the client named.
func (a *answer) useDatabase(database string) {
	if database == "" {
		a.caps &^= capConnectWithDB
		a.database = nil
	} else {
		a.caps |= capConnectWithDB
		a.database = append([]byte(database), 0)
	}
	binary.LittleEndian.PutUint32(a.fixed, a.caps)
}

// forServer is the client's answer with the real user and the proxy's proof.
func (a *answer) forServer(user, plugin string, proof []byte) []byte {
	p := append([]byte(nil), a.fixed...)
	p = append(p, user...)
	p = append(p, 0)
	if a.caps&capPluginAuthLenenc != 0 {
		p = appendLenenc(p, uint64(len(proof)))
	} else {
		p = append(p, byte(len(proof)))
	}
	p = append(p, proof...)
	p = append(p, a.database...)
	p = append(p, plugin...)
	p = append(p, 0)
	return append(p, a.tail...)
}

// parseSwitch reads a server's request to use another login method.
func parseSwitch(p []byte) (plugin string, challenge []byte, err error) {
	name, challenge, found := bytes.Cut(p[1:], []byte{0})
	if !found {
		return "", nil, errors.New("mariadb: the server asked for a login method older than siphon speaks")
	}
	return string(name), challenge, nil
}

// errText is the message of an error packet.
func errText(p []byte) string {
	if len(p) > 9 && p[3] == '#' {
		return string(p[9:])
	}
	if len(p) > 3 {
		return string(p[3:])
	}
	return "error"
}

func readPacket(r io.Reader) (payload []byte, seq byte, err error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, 0, err
	}
	size := int(header[0]) | int(header[1])<<8 | int(header[2])<<16
	// A login packet is small. This is also what stops a server from making
	// the proxy read without end.
	if size > 1<<20 {
		return nil, 0, fmt.Errorf("mariadb: login packet of %d bytes", size)
	}
	payload = make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, 0, err
	}
	return payload, header[3], nil
}

func writePacket(w io.Writer, seq byte, payload []byte) error {
	n := len(payload)
	packet := append([]byte{byte(n), byte(n >> 8), byte(n >> 16), seq}, payload...)
	_, err := w.Write(packet)
	return err
}

// lenenc reads a length-encoded integer and says how many bytes it took.
func lenenc(p []byte) (value uint64, size int, ok bool) {
	if len(p) == 0 {
		return 0, 0, false
	}
	switch p[0] {
	case 0xfc:
		if len(p) < 3 {
			return 0, 0, false
		}
		return uint64(binary.LittleEndian.Uint16(p[1:])), 3, true
	case 0xfd:
		if len(p) < 4 {
			return 0, 0, false
		}
		return uint64(p[1]) | uint64(p[2])<<8 | uint64(p[3])<<16, 4, true
	case 0xfe:
		if len(p) < 9 {
			return 0, 0, false
		}
		return binary.LittleEndian.Uint64(p[1:]), 9, true
	case 0xfb, 0xff:
		return 0, 0, false
	default:
		return uint64(p[0]), 1, true
	}
}

func appendLenenc(p []byte, n uint64) []byte {
	switch {
	case n < 251:
		return append(p, byte(n))
	case n < 1<<16:
		return binary.LittleEndian.AppendUint16(append(p, 0xfc), uint16(n))
	default:
		return append(p, 0xfd, byte(n), byte(n>>8), byte(n>>16))
	}
}

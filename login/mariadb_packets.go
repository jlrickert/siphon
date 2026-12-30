package login

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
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
	bad := refusal("the server's greeting is not one siphon understands")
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
		return nil, refusal("the server is too old for siphon to log in to")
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
	bad := refusal("the client's answer is not one siphon understands")
	if len(p) < 32 {
		return nil, bad
	}
	a := &answer{caps: binary.LittleEndian.Uint32(p), fixed: append([]byte(nil), p[:32]...)}
	if a.caps&capProtocol41 == 0 || a.caps&capPluginAuth == 0 {
		return nil, refusal("the client is too old for siphon")
	}
	if a.caps&capNotOffered != 0 {
		return nil, refusal("the client asked for TLS or compression, which the socket does not offer")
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
		// Compared so, as a length the client made up can be past any int.
		if !ok || n > uint64(len(p)-at-size) {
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

// setCaps changes what the answer says the client can do.
func (a *answer) setCaps(caps uint32) {
	a.caps = caps
	binary.LittleEndian.PutUint32(a.fixed, caps)
}

// useDatabase makes the answer name database, or none when it is empty,
// whatever the client named.
func (a *answer) useDatabase(database string) {
	if database == "" {
		a.setCaps(a.caps &^ capConnectWithDB)
		a.database = nil
	} else {
		a.setCaps(a.caps | capConnectWithDB)
		a.database = append([]byte(database), 0)
	}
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
		return "", nil, refusal("the server asked for a login method older than siphon speaks")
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
		return nil, 0, fmt.Errorf("login packet of %d bytes", size)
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

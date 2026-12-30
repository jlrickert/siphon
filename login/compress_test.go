package login

import (
	"bytes"
	"compress/zlib"
	"crypto/tls"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// peer is the server's end of a compressed connection. It checks what a
// server does: that the frames of a command are numbered from 0 on.
type peer struct {
	t *testing.T
	net.Conn
	next byte
	buf  []byte
}

// pipe is a compressed connection and its server.
func pipe(t *testing.T) (*compressed, *peer) {
	t.Helper()
	a, b := net.Pipe()
	deadline := time.Now().Add(time.Minute) // for a small machine under the race detector
	require.NoError(t, a.SetDeadline(deadline))
	require.NoError(t, b.SetDeadline(deadline))
	t.Cleanup(func() { _, _ = a.Close(), b.Close() })
	return newCompressed(a), &peer{t: t, Conn: b}
}

func (p *peer) frame() {
	var head [7]byte
	_, err := io.ReadFull(p.Conn, head[:])
	require.NoError(p.t, err)
	require.Equal(p.t, p.next, head[3], "the frame's number")
	p.next++
	body := make([]byte, length(head[:]))
	_, err = io.ReadFull(p.Conn, body)
	require.NoError(p.t, err)
	if plain := length(head[4:]); plain > 0 {
		r, err := zlib.NewReader(bytes.NewReader(body))
		require.NoError(p.t, err)
		body, err = io.ReadAll(r)
		require.NoError(p.t, err)
		require.Len(p.t, body, plain)
	}
	p.buf = append(p.buf, body...)
}

func (p *peer) take(n int) []byte {
	for len(p.buf) < n {
		p.frame()
	}
	out := p.buf[:n:n]
	p.buf = p.buf[n:]
	return out
}

// packet reads one packet of the client's.
func (p *peer) packet() []byte {
	return p.take(length(p.take(4)))
}

// command reads the first packet of a command.
func (p *peer) command() []byte {
	require.Empty(p.t, p.buf, "a command has a frame of its own")
	p.next = 0
	return p.packet()
}

// send sends b in one frame.
func (p *peer) send(b []byte, pack bool) {
	body, plain := b, 0
	if pack {
		var out bytes.Buffer
		w := zlib.NewWriter(&out)
		_, _ = w.Write(b)
		_ = w.Close()
		body, plain = out.Bytes(), len(b)
	}
	head := make([]byte, 7)
	putLength(head, len(body))
	head[3] = p.next
	p.next++
	putLength(head[4:], plain)
	_, err := p.Write(append(head, body...))
	require.NoError(p.t, err)
}

// packets is payloads as packets numbered from first.
func packets(first byte, payloads ...[]byte) []byte {
	var out []byte
	for _, p := range payloads {
		head := make([]byte, 4)
		putLength(head, len(p))
		head[3] = first
		first++
		out = append(append(out, head...), p...)
	}
	return out
}

// dice writes b in pieces of any size, heads cut in two among them.
func dice(t *testing.T, w io.Writer, b []byte) {
	for len(b) > 0 {
		n := min(len(b), 1+rand.IntN(3))
		if rand.IntN(2) == 0 {
			n = min(len(b), 1+rand.IntN(40_000))
		}
		if _, err := w.Write(b[:n]); err != nil {
			t.Error(err)
			return
		}
		b = b[n:]
	}
}

func noise(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.Uint32())
	}
	return b
}

func TestCompressed_CommandsAndReplies(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ command, reply []byte }{
		"small":       {[]byte("\x03select 1"), []byte("ok")},
		"words":       {bytes.Repeat([]byte("insert "), 9000), bytes.Repeat([]byte("row "), 50_000)},
		"noise":       {noise(100_000), noise(100_000)},
		"a full 16MB": {bytes.Repeat([]byte{7}, maxPayload), bytes.Repeat([]byte{8}, maxPayload)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn, server := pipe(t)
			rounds := 5
			if len(c.command) == maxPayload {
				rounds = 2 // each is slow under the race detector
			}
			for range rounds {
				full := [][]byte{c.command}
				if len(c.command) == maxPayload {
					full = append(full, []byte("and more")) // it goes on
				}
				go dice(t, conn, packets(0, full...))
				require.True(t, bytes.Equal(c.command, server.command()))
				if len(c.command) == maxPayload {
					require.Equal(t, "and more", string(server.packet()))
				}
				// A server numbers its packets on from the frames it got.
				reply := packets(server.next, c.reply, []byte("second"), nil)
				cut := len(reply) / 2
				go func() {
					for at := 0; at < cut; at += maxPayload {
						server.send(reply[at:min(at+maxPayload, cut)], true)
					}
					server.send(reply[cut:cut+1], false) // a frame may be a byte
					for at := cut + 1; at < len(reply); at += maxPayload {
						server.send(reply[at:min(at+maxPayload, len(reply))], len(c.reply) > 100)
					}
				}()
				first := byte(1)
				if len(c.command) == maxPayload {
					first = 2
				}
				got := make([]byte, len(reply))
				_, err := io.ReadFull(conn, got)
				require.NoError(t, err)
				require.True(t, bytes.Equal(packets(first, c.reply, []byte("second"), nil), got), "the reply, numbered as the client counts")
			}
		})
	}
}

// Commands with no reply, and a client that sends a file: more packets than
// there are numbers, with nothing from the server in between.
func TestCompressed_LongRuns(t *testing.T) {
	t.Parallel()
	conn, server := pipe(t)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for range 3 {
			dice(t, conn, packets(0, []byte("\x19close")))
		}
		dice(t, conn, packets(0, []byte("\x03load data")))
	}()
	for range 3 {
		require.Equal(t, "\x19close", string(server.command()))
	}
	require.Equal(t, "\x03load data", string(server.command()))
	<-sent
	go server.send(packets(server.next, []byte("\xfbfile")), false)
	got := make([]byte, 9)
	_, err := io.ReadFull(conn, got)
	require.NoError(t, err)
	require.Equal(t, packets(1, []byte("\xfbfile")), got)

	const n = 700
	go func() {
		for i := range n {
			dice(t, conn, packets(byte(2+i), bytes.Repeat([]byte{byte(i)}, 300)))
		}
		dice(t, conn, packets(byte(2+n&0xff), nil))
	}()
	for i := range n {
		require.Equal(t, bytes.Repeat([]byte{byte(i)}, 300), server.packet())
	}
	require.Empty(t, server.packet())
	number := byte((2 + n + 1) & 0xff)
	go server.send(packets(99, []byte("ok")), false)
	_, err = io.ReadFull(conn, got[:6])
	require.NoError(t, err)
	require.Equal(t, packets(number, []byte("ok")), got[:6])
}

func TestCompressed_RefusesWhatIsDamaged(t *testing.T) {
	t.Parallel()
	pack := func(b []byte) []byte {
		var out bytes.Buffer
		w := zlib.NewWriter(&out)
		_, _ = w.Write(b)
		_ = w.Close()
		return out.Bytes()
	}
	frame := func(body []byte, size, plain int) []byte {
		head := make([]byte, 7)
		putLength(head, size)
		putLength(head[4:], plain)
		return append(head, body...)
	}
	big := pack(make([]byte, 10<<20))
	for name, c := range map[string]struct {
		sent []byte
		says string
	}{
		"more than it says": {frame(big, len(big), 1000), "holds 1001 bytes, not the 1000"},
		"less than it says": {frame(pack([]byte("abc")), len(pack([]byte("abc"))), 1000), "holds 3 bytes"},
		"not zlib":          {frame([]byte("not at all"), 10, 1000), "a compressed frame"},
		"cut short":         {frame([]byte("abc"), 1000, 0), "unexpected EOF"},
		"cut in the head":   {[]byte{1, 0}, "unexpected EOF"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn, server := pipe(t)
			go func() {
				_, _ = server.Write(c.sent)
				_ = server.Close()
			}()
			_, err := io.ReadAll(conn)
			require.ErrorContains(t, err, c.says)
			require.LessOrEqual(t, conn.ready.Cap(), 64<<10, "no more was unpacked than the frame said")
		})
	}
}

// Compression is asked for when it is wanted and offered, begins after the
// login, and the client knows nothing of it.
func TestMariaDB_Compress(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ wanted, offered, tls bool }{
		"both": {true, true, false}, "over TLS": {true, true, true}, "not offered": {true, false, false}, "not wanted": {false, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			offer := mariaOffer()
			caps := uint16(0)
			if c.offered {
				caps |= capCompress
			}
			if c.tls {
				caps |= capSSL
			}
			certificate := selfSigned(t)
			dial, _, _ := fakeServer(t, func(server net.Conn) {
				greeting := offer.forClient(offer.scramble)
				at := len(offer.head) + 9
				binary.LittleEndian.PutUint16(greeting[at:], binary.LittleEndian.Uint16(greeting[at:])|caps)
				_ = writePacket(server, 0, greeting)
				if c.tls {
					request, _, err := readPacket(server)
					if err != nil || len(request) != 32 {
						t.Errorf("no request for TLS: %v", err)
						return
					}
					server = tls.Server(server, certificate)
				}
				login, seq, err := readPacket(server)
				if err != nil {
					t.Error(err)
					return
				}
				asked := binary.LittleEndian.Uint32(login)&capCompress != 0
				if asked != (c.wanted && c.offered) {
					t.Errorf("asked for compression: %v", asked)
				}
				_ = writePacket(server, seq+1, []byte{0, 0, 0, 2, 0, 0, 0})
				if !asked {
					command, _, _ := readPacket(server)
					_ = writePacket(server, 1, command)
					return
				}
				p := &peer{t: t, Conn: server}
				p.send(packets(p.next, p.command()), false)
			})
			client, proxySide := net.Pipe()
			t.Cleanup(func() { _ = client.Close() })
			s := server(dial, "shop")
			s.Compress = c.wanted
			go func() {
				conn, err := MariaDB(t.Context(), proxySide, s)
				if err != nil {
					t.Error(err)
					_ = proxySide.Close()
					return
				}
				splice(proxySide, conn)
			}()
			seen := mariaClient(t, client, []byte("shop\x00"))
			require.Zero(t, seen.caps&capCompress, "the socket offers none")
			_, _, err := readPacket(client)
			require.NoError(t, err)
			require.NoError(t, writePacket(client, 0, bytes.Repeat([]byte("select "), 100)))
			got, seq, err := readPacket(client)
			require.NoError(t, err)
			require.Equal(t, byte(1), seq)
			require.Equal(t, bytes.Repeat([]byte("select "), 100), got)
		})
	}
}

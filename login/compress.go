package login

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"io"
	"net"
	"sync"
)

// compressMin is the least worth compressing; MariaDB's own clients leave
// less than this alone too.
const compressMin = 150

// maxPayload is the most one packet, or one frame, says it holds. A packet
// that full is continued by the next.
const maxPayload = 1<<24 - 1

// compressed is a MariaDB server's connection once the login agreed on
// compression (CLIENT_COMPRESS). Whoever reads and writes it speaks the
// protocol without: each write goes out in frames, compressed where that
// helps, and frames that come in are unpacked.
//
// A frame has a number of its own, in one count for both directions, that
// starts over with each command; a server refuses one out of order. It then
// numbers the packets of its reply on from the frames it got, not from the
// packets, so they are numbered again here as the client counts them. That
// takes a client that reads a command's reply before it sends the next
// command, or sends one that has none, as every client siphon runs does.
type compressed struct {
	net.Conn

	mu    sync.Mutex
	frame byte // the number of the next frame, either way
	reply byte // the number of the next packet for the client
	last  byte // of the client's last packet
	spoke bool // whether the server said anything since it

	// Of what the client sends: how much of a packet is still to come, the
	// start of a head, and what packs frames.
	toCome  int
	held    []byte
	deflate *zlib.Writer

	// Of what the server sends: where in its packets it is, what is
	// unpacked and not read, and what unpacks.
	in    walk
	ready bytes.Buffer
	z     io.ReadCloser
}

// walk follows a stream of packets, each a length of three bytes, a number
// and so many bytes more.
type walk struct {
	head [3]byte
	n    int // bytes of the head seen
	body int // bytes of the packet still to come
}

func newCompressed(conn net.Conn) *compressed {
	deflate, _ := zlib.NewWriterLevel(io.Discard, zlib.BestSpeed) // the level is one it knows
	return &compressed{Conn: conn, deflate: deflate}
}

// Write sends p, whole packets or not, in frames. What follows the start of
// a command is not put in the frame of the command before it. The start of
// a packet's head alone is held until the rest comes: it does not say yet
// what it begins.
func (c *compressed) Write(p []byte) (int, error) {
	data := append(c.held, p...)
	c.held = nil
	start := 0
	for at := 0; at < len(data); {
		if c.toCome > 0 {
			n := min(c.toCome, len(data)-at)
			c.toCome -= n
			at += n
			continue
		}
		if len(data)-at < 4 {
			c.held = append([]byte(nil), data[at:]...)
			data = data[:at]
			break
		}
		if c.begins(data[at+3]) {
			if err := c.send(data[start:at]); err != nil {
				return 0, err
			}
			start = at
			c.mu.Lock()
			c.frame = 0
			c.mu.Unlock()
		}
		c.mu.Lock()
		c.last, c.reply, c.spoke = data[at+3], data[at+3]+1, false
		c.mu.Unlock()
		c.toCome = length(data[at:])
		at += 4
	}
	if err := c.send(data[start:]); err != nil {
		return 0, err
	}
	return len(p), nil
}

// begins reports whether a packet of the client's with this number is a new
// command: 0 is, unless it follows 255 in one long run of packets.
func (c *compressed) begins(number byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return number == 0 && (c.last != 255 || c.spoke)
}

// send writes b in as many frames as it takes.
func (c *compressed) send(b []byte) error {
	for len(b) > 0 {
		n := min(len(b), maxPayload)
		if err := c.sendFrame(b[:n]); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

func (c *compressed) sendFrame(b []byte) error {
	var out bytes.Buffer
	out.Write(make([]byte, 7))
	plain := 0 // what a frame says that is not compressed
	if len(b) >= compressMin {
		c.deflate.Reset(&out)
		if _, err := c.deflate.Write(b); err != nil {
			return err
		}
		if err := c.deflate.Close(); err != nil {
			return err
		}
		plain = len(b)
	}
	if plain == 0 || out.Len()-7 >= len(b) {
		out.Truncate(7)
		out.Write(b)
		plain = 0
	}
	frame := out.Bytes()
	putLength(frame, len(frame)-7)
	putLength(frame[4:], plain)
	c.mu.Lock()
	frame[3] = c.frame
	c.frame++
	c.mu.Unlock()
	_, err := c.Conn.Write(frame)
	return err
}

// Read gives what the server sent, unpacked.
func (c *compressed) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for c.ready.Len() == 0 {
		if err := c.readFrame(); err != nil {
			return 0, err
		}
	}
	return c.ready.Read(p)
}

func (c *compressed) readFrame() error {
	var head [7]byte
	if _, err := io.ReadFull(c.Conn, head[:]); err != nil {
		return err
	}
	c.ready.Reset()
	size, plain := length(head[:]), length(head[4:])
	body := io.LimitReader(c.Conn, int64(size))
	want := size
	if plain > 0 {
		want = plain
		if err := c.inflate(body, plain); err != nil {
			return err
		}
	} else if _, err := c.ready.ReadFrom(body); err != nil {
		return err
	}
	if c.ready.Len() != want {
		if plain == 0 {
			return io.ErrUnexpectedEOF
		}
		return fmt.Errorf("mariadb: a compressed frame holds %d bytes, not the %d it says", c.ready.Len(), want)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frame, c.spoke = head[3]+1, true
	c.renumber(c.ready.Bytes())
	return nil
}

// inflate unpacks a frame's body, and no more of it than the frame says it
// holds.
func (c *compressed) inflate(body io.Reader, plain int) error {
	packed, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	r := bytes.NewReader(packed)
	if c.z == nil {
		c.z, err = zlib.NewReader(r)
	} else {
		err = c.z.(zlib.Resetter).Reset(r, nil)
	}
	if err == nil {
		_, err = c.ready.ReadFrom(io.LimitReader(c.z, int64(plain)+1))
	}
	if err != nil {
		return fmt.Errorf("mariadb: a compressed frame: %w", err)
	}
	return nil
}

// renumber gives the packets that begin in b the numbers the client waits
// for. A packet's head may be spread over frames.
func (c *compressed) renumber(b []byte) {
	for len(b) > 0 {
		if c.in.body > 0 {
			n := min(c.in.body, len(b))
			c.in.body -= n
			b = b[n:]
			continue
		}
		if c.in.n == 3 {
			b[0] = c.reply
			c.reply++
			c.in.body, c.in.n = length(c.in.head[:]), 0
		} else {
			c.in.head[c.in.n] = b[0]
			c.in.n++
		}
		b = b[1:]
	}
}

func length(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 }

func putLength(b []byte, n int) { b[0], b[1], b[2] = byte(n), byte(n>>8), byte(n>>16) }

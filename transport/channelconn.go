package transport

import (
	"io"
	"net"
	"sync"
	"time"
)

// channelConn is siphon's own client's connection to the far address: an
// SSH channel behind two pipes, one for each direction.
//
// An SSH channel has no deadlines, and database drivers set them, to give
// up on a server and to stop when their context ends; the pipes have them.
// There are two so that one direction can end without the other, as on a
// socket: CloseWrite passes the end of what is sent on to the channel and
// still reads the answer, and the far end's end of stream ends Read
// without ending Write. This is what the ssh program's connections do, and
// a connection behaves the same whichever client carries it.
type channelConn struct {
	in      net.Conn // read here: what the channel sends
	out     net.Conn // written here: what goes to the channel
	channel net.Conn
	once    sync.Once
}

// newChannelConn starts copying between the pipes and channel, which is
// closed once both directions have ended, or by Close.
func newChannelConn(channel net.Conn) *channelConn {
	in, inFeed := net.Pipe()
	outDrain, out := net.Pipe()
	c := &channelConn{in: in, out: out, channel: channel}

	var copies sync.WaitGroup
	copies.Go(func() {
		_, _ = io.Copy(inFeed, channel)
		// The far end is done sending, or the channel is gone: Read sees
		// the end of the stream.
		_ = inFeed.Close()
	})
	copies.Go(func() {
		_, _ = io.Copy(channel, outDrain)
		// Nothing more is sent: say so to the far end, which may still
		// answer. When the channel is gone instead, Write fails from now
		// on rather than waiting for ever.
		if half, ok := channel.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		}
		_ = outDrain.Close()
	})
	go func() {
		copies.Wait()
		_ = channel.Close()
	}()
	return c
}

func (c *channelConn) Read(p []byte) (int, error)  { return c.in.Read(p) }
func (c *channelConn) Write(p []byte) (int, error) { return c.out.Write(p) }

// CloseWrite ends what is sent; Read goes on until the far end is done.
func (c *channelConn) CloseWrite() error { return c.out.Close() }

// Close ends both directions and the channel. It is safe to call more than
// once.
func (c *channelConn) Close() error {
	c.once.Do(func() {
		_ = c.in.Close()
		_ = c.out.Close()
		_ = c.channel.Close()
	})
	return nil
}

func (c *channelConn) LocalAddr() net.Addr  { return c.channel.LocalAddr() }
func (c *channelConn) RemoteAddr() net.Addr { return c.channel.RemoteAddr() }

func (c *channelConn) SetDeadline(t time.Time) error {
	if err := c.in.SetReadDeadline(t); err != nil {
		return err
	}
	return c.out.SetWriteDeadline(t)
}

func (c *channelConn) SetReadDeadline(t time.Time) error  { return c.in.SetReadDeadline(t) }
func (c *channelConn) SetWriteDeadline(t time.Time) error { return c.out.SetWriteDeadline(t) }

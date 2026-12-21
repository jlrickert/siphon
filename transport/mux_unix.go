//go:build unix

package transport

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
)

// The parts of OpenSSH's multiplexing protocol (PROTOCOL.mux) that a stdio
// forward uses: what `ssh -S ctl -W host:port` says to a master.
const (
	muxMsgHello          = 0x00000001
	muxCNewStdioFwd      = 0x10000008
	muxSPermissionDenied = 0x80000002
	muxSFailure          = 0x80000003
	muxSSessionOpened    = 0x80000006
	muxVersion           = 4

	// muxMaxPacket bounds what is read from the master; its answers are a
	// few bytes.
	muxMaxPacket = 256 * 1024
)

// muxRefusal is the master's answer when the SSH host would not open the
// channel, or the master would not ask.
type muxRefusal struct{ reason string }

func (e *muxRefusal) Error() string { return e.reason }

// muxStdioForward asks the master on the control socket ctl for a channel
// to host:port, as the SSH host sees it, and returns the connection to it.
//
// The master is handed one end of a new socket pair as the forward's
// standard input and output, and carries it to the channel itself. The
// other end is returned, together with the control connection, which has
// to stay open for as long as the forward is used: the master ends the
// channel when it closes.
func muxStdioForward(ctx context.Context, ctl, host string, port int) (net.Conn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", ctl)
	if err != nil {
		return nil, fmt.Errorf("reaching the ssh master: %w", err)
	}
	control := conn.(*net.UnixConn)
	ok := false
	defer func() {
		if !ok {
			_ = control.Close()
		}
	}()
	// The master answers only once the SSH host has; the context bounds
	// the wait.
	if deadline, has := ctx.Deadline(); has {
		_ = control.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { _ = control.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	if err := muxHello(control); err != nil {
		return nil, err
	}

	ours, theirs, err := socketPair()
	if err != nil {
		return nil, err
	}
	// The master's end is kept open here until the master has answered,
	// which it does only after taking its copies. A socket whose last
	// descriptor is in flight can be reclaimed by the kernel's collector of
	// unreachable sockets (macOS does), and the master then reads an end
	// of stream from a forward nobody closed.
	defer func() { _ = theirs.Close() }()
	defer func() {
		if !ok {
			_ = ours.Close()
		}
	}()

	const requestID = 1
	var request []byte
	request = binary.BigEndian.AppendUint32(request, muxCNewStdioFwd)
	request = binary.BigEndian.AppendUint32(request, requestID)
	request = appendString(request, "") // reserved
	request = appendString(request, host)
	request = binary.BigEndian.AppendUint32(request, uint32(port))
	if err := writePacket(control, request); err != nil {
		return nil, err
	}
	// Its standard input, then its standard output: the same socket.
	for range 2 {
		if err := sendFD(control, theirs); err != nil {
			return nil, err
		}
	}

	reply, err := readPacket(control)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("the ssh master did not answer: %w", err)
	}
	kind, rest, err := takeUint32(reply)
	if err != nil {
		return nil, err
	}
	id, rest, err := takeUint32(rest)
	if err != nil {
		return nil, err
	}
	if id != requestID {
		return nil, fmt.Errorf("the ssh master answered request %d, not %d", id, requestID)
	}
	switch kind {
	case muxSSessionOpened:
	case muxSFailure, muxSPermissionDenied:
		reason, _, err := takeString(rest)
		if err != nil {
			reason = "refused"
		}
		return nil, &muxRefusal{reason: reason}
	default:
		return nil, fmt.Errorf("the ssh master answered with message %#x", kind)
	}

	stop()
	_ = control.SetDeadline(time.Time{})
	data, err := net.FileConn(ours)
	if err != nil {
		return nil, fmt.Errorf("the forward's socket: %w", err)
	}
	_ = ours.Close()
	ok = true
	return &muxConn{UnixConn: data.(*net.UnixConn), control: control}, nil
}

// muxConn is a stdio forward: the socket the master carries to the channel,
// and the control connection that keeps the channel open.
type muxConn struct {
	*net.UnixConn
	control *net.UnixConn
	once    sync.Once
	err     error
}

// Close ends the forward. The master sees the socket close, and ends the
// channel once its control connection goes too.
func (c *muxConn) Close() error {
	c.once.Do(func() {
		c.err = c.UnixConn.Close()
		_ = c.control.Close()
	})
	return c.err
}

// muxHello exchanges the protocol's greeting with the master.
func muxHello(control *net.UnixConn) error {
	var hello []byte
	hello = binary.BigEndian.AppendUint32(hello, muxMsgHello)
	hello = binary.BigEndian.AppendUint32(hello, muxVersion)
	if err := writePacket(control, hello); err != nil {
		return err
	}
	reply, err := readPacket(control)
	if err != nil {
		return fmt.Errorf("the ssh master did not greet: %w", err)
	}
	kind, rest, err := takeUint32(reply)
	if err != nil {
		return err
	}
	version, _, err := takeUint32(rest)
	if err != nil {
		return err
	}
	if kind != muxMsgHello {
		return fmt.Errorf("the ssh master greeted with message %#x", kind)
	}
	if version != muxVersion {
		return fmt.Errorf("the ssh master speaks multiplexing protocol %d, not %d", version, muxVersion)
	}
	// Extensions follow; none is used.
	return nil
}

// socketPair returns both ends of a new unix stream socket pair, neither
// inherited by programs started meanwhile.
func socketPair() (*os.File, *os.File, error) {
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, fmt.Errorf("making a socket pair: %w", err)
	}
	return os.NewFile(uintptr(fds[0]), "forward"), os.NewFile(uintptr(fds[1]), "forward-master"), nil
}

// sendFD passes a descriptor over the control connection, with the one
// byte the master reads alongside it.
func sendFD(control *net.UnixConn, file *os.File) error {
	raw, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var sendErr error
	err = raw.Control(func(fd uintptr) {
		_, _, sendErr = control.WriteMsgUnix([]byte{0}, syscall.UnixRights(int(fd)), nil)
	})
	if err == nil {
		err = sendErr
	}
	if err != nil {
		return fmt.Errorf("passing the forward's socket to the ssh master: %w", err)
	}
	return nil
}

// writePacket writes one message, with its length in front, in one write:
// the descriptors that follow must not be read as part of it.
func writePacket(w io.Writer, body []byte) error {
	packet := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(body)), uint32(len(body)))
	packet = append(packet, body...)
	if _, err := w.Write(packet); err != nil {
		return fmt.Errorf("writing to the ssh master: %w", err)
	}
	return nil
}

func readPacket(r io.Reader) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size > muxMaxPacket {
		return nil, fmt.Errorf("a message of %d bytes from the ssh master", size)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

func appendString(b []byte, s string) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

var errShortMessage = errors.New("a short message from the ssh master")

func takeUint32(b []byte) (uint32, []byte, error) {
	if len(b) < 4 {
		return 0, nil, errShortMessage
	}
	return binary.BigEndian.Uint32(b), b[4:], nil
}

func takeString(b []byte) (string, []byte, error) {
	size, rest, err := takeUint32(b)
	if err != nil {
		return "", nil, err
	}
	if uint32(len(rest)) < size {
		return "", nil, errShortMessage
	}
	return string(rest[:size]), rest[size:], nil
}

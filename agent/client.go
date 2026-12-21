package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"syscall"

	"github.com/jlrickert/cli-toolkit/broker"
)

// Client talks to an agent through its socket.
type Client struct {
	socket string
	http   *http.Client
}

// NewClient returns a client of the agent on the socket at path.
func NewClient(path string) *Client {
	t := broker.Transport(path)
	// A session holds its connection for as long as it lasts; nothing is
	// gained by keeping connections for later.
	t.DisableKeepAlives = true
	return &Client{socket: path, http: &http.Client{Transport: t}}
}

// Socket is the agent's socket.
func (c *Client) Socket() string { return c.socket }

// Session is a session of the agent: a socket whose every connection the
// agent has logged in to the database. It lasts until Close, or until the
// agent ends it (it was locked or stopped).
type Session struct {
	id     string
	socket string
	cancel context.CancelFunc
	body   io.ReadCloser

	done chan struct{}
	err  error
}

// Socket is the path of the session's unix socket. A client connects to it
// with any user and no password, and asks for no TLS (MariaDB's tools need
// --skip-ssl).
func (s *Session) Socket() string { return s.socket }

// ID names the session in the agent's log.
func (s *Session) ID() string { return s.id }

// Done is closed when the session has ended.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err says why the session ended: the agent's *Error when the agent ended
// it, nil when it was closed or is still open.
func (s *Session) Err() error {
	select {
	case <-s.done:
		return s.err
	default:
		return nil
	}
}

// Close ends the session. The agent then closes the socket and every
// connection to it.
func (s *Session) Close() error {
	s.cancel()
	_ = s.body.Close()
	<-s.done
	return nil
}

// Session asks for a session. It waits, as the agent does, to be unlocked
// and then for a person's yes; onState, when set, is told each time it
// starts to wait. ctx bounds the wait only: once the session is there, it
// lasts until Close.
func (c *Client) Session(ctx context.Context, req SessionRequest, onState func(State)) (*Session, error) {
	// The request outlives ctx, because the session is its response.
	reqCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopWatching := context.AfterFunc(ctx, cancel)

	res, err := c.send(reqCtx, http.MethodPost, pathSession, encodeRequest(req))
	if err != nil {
		stopWatching()
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	giveUp := func(err error) (*Session, error) {
		stopWatching()
		cancel()
		_ = res.Body.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	lines := bufio.NewReader(io.LimitReader(res.Body, 1<<20))
	for {
		l, err := readLine(lines)
		if err != nil {
			return giveUp(fmt.Errorf("the agent stopped answering: %w", err))
		}
		switch l.Type {
		case lineState:
			if onState != nil && l.Until != nil {
				onState(State{For: l.State, Until: *l.Until})
			}
		case lineError:
			return giveUp(&Error{Code: l.Code, Message: l.Message})
		case lineSession:
			if !stopWatching() {
				return giveUp(ctx.Err())
			}
			s := &Session{id: l.ID, socket: l.Socket, cancel: cancel, body: res.Body, done: make(chan struct{})}
			go s.watch(lines)
			return s, nil
		default:
			return giveUp(fmt.Errorf("the agent answered with a line of type %q", l.Type))
		}
	}
}

// watch reads the session's response until it ends.
func (s *Session) watch(lines *bufio.Reader) {
	for {
		l, err := readLine(lines)
		if err != nil {
			break
		}
		if l.Type == lineEnded || l.Type == lineError {
			s.err = &Error{Code: l.Code, Message: l.Message}
			break
		}
	}
	s.cancel()
	_ = s.body.Close()
	close(s.done)
}

func readLine(r *bufio.Reader) (line, error) {
	var l line
	data, err := r.ReadBytes('\n')
	if len(bytes.TrimSpace(data)) == 0 && err != nil {
		return l, err
	}
	if err := json.Unmarshal(data, &l); err != nil {
		return l, fmt.Errorf("the agent's answer is not what siphon reads: %w", err)
	}
	return l, nil
}

// Status reports the agent's state.
func (c *Client) Status(ctx context.Context) (Status, error) {
	l, err := c.do(ctx, http.MethodGet, pathStatus, nil)
	if err != nil {
		return Status{}, err
	}
	if l.Type != lineStatus || l.Status == nil {
		return Status{}, fmt.Errorf("the agent answered with a line of type %q", l.Type)
	}
	return *l.Status, nil
}

// Unlock opens the agent's vault with passphrase.
func (c *Client) Unlock(ctx context.Context, passphrase []byte) error {
	_, err := c.do(ctx, http.MethodPost, pathUnlock, map[string]string{"passphrase": string(passphrase)})
	return err
}

// Lock locks the agent, which ends every session.
func (c *Client) Lock(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodPost, pathLock, struct{}{})
	return err
}

// Stop asks the agent to stop.
func (c *Client) Stop(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodPost, pathStop, struct{}{})
	return err
}

func (c *Client) do(ctx context.Context, method, path string, in any) (line, error) {
	res, err := c.send(ctx, method, path, in)
	if err != nil {
		return line{}, err
	}
	defer func() { _ = res.Body.Close() }()
	return readLine(bufio.NewReader(io.LimitReader(res.Body, 1<<20)))
}

// send makes a request, and turns an answer that is not a success into the
// agent's error.
func (c *Client) send(ctx context.Context, method, path string, in any) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://agent"+path, body)
	if err != nil {
		return nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		if notRunning(err) {
			return nil, fmt.Errorf("%w on %s", ErrNotRunning, c.socket)
		}
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer func() { _ = res.Body.Close() }()
		l, err := readLine(bufio.NewReader(io.LimitReader(res.Body, 1<<20)))
		if err != nil || l.Type != lineError {
			return nil, fmt.Errorf("the agent answered %s", res.Status)
		}
		return nil, &Error{Code: l.Code, Message: l.Message}
	}
	return res, nil
}

// notRunning reports whether err means nothing listens on the socket.
func notRunning(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

// Package scope owns what one operation opens: links, sessions and a
// private directory. Closing the scope closes them in the reverse of the
// order they were opened, so a session goes before the link it runs over.
package scope

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
)

// ErrClosed is returned for what is opened in a scope that has been closed.
var ErrClosed = errors.New("scope is closed")

// Scope owns what one operation opens. It is safe for concurrent use.
type Scope struct {
	rt *toolkit.Runtime

	mu      sync.Mutex
	closers []func() error
	dir     string
	closed  bool
}

// New returns an empty scope whose files go through rt.
func New(rt *toolkit.Runtime) *Scope { return &Scope{rt: rt} }

// Add has the scope call close when it is closed. On a closed scope close
// is called at once and ErrClosed returned.
func (s *Scope) Add(close func() error) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.Join(ErrClosed, close())
	}
	s.closers = append(s.closers, close)
	s.mu.Unlock()
	return nil
}

// Link connects to t through connector, for the scope to close.
func (s *Scope) Link(ctx context.Context, connector engine.Connector, t engine.Target, need engine.Need) (engine.Link, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	link, err := connector.Connect(ctx, t, need)
	if err != nil {
		return nil, err
	}
	if err := s.Add(link.Close); err != nil {
		return nil, err
	}
	return link, nil
}

// Session opens a session of e over link, in database, for the scope to
// close.
func (s *Scope) Session(ctx context.Context, e engine.Engine, link engine.Link, database string) (engine.Session, error) {
	if s.isClosed() {
		return nil, ErrClosed
	}
	session, err := e.Open(ctx, link, database)
	if err != nil {
		return nil, err
	}
	if err := s.Add(session.Close); err != nil {
		return nil, err
	}
	return session, nil
}

// PrivateDir returns a directory only the current user can enter, made
// under the runtime's temporary directory the first time it is asked for
// and removed with everything in it when the scope closes.
func (s *Scope) PrivateDir() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", ErrClosed
	}
	if s.dir != "" {
		return s.dir, nil
	}
	dir, err := MakePrivateDir(s.rt)
	if err != nil {
		return "", err
	}
	s.dir = dir
	s.closers = append(s.closers, func() error { return s.rt.Remove(dir, true) })
	return dir, nil
}

// MakePrivateDir makes a new directory, 0700, under the runtime's temporary
// directory, and returns its path in the runtime.
func MakePrivateDir(rt *toolkit.Runtime) (string, error) {
	dir := filepath.Join(rt.GetTempDir(), "siphon-"+rand.Text()[:12])
	// With parents: a runtime's temporary directory need not exist yet.
	if err := rt.Mkdir(filepath.Dir(dir), 0o755, true); err != nil {
		return "", fmt.Errorf("creating a private directory: %w", err)
	}
	if err := rt.Mkdir(dir, 0o700, false); err != nil {
		return "", fmt.Errorf("creating a private directory: %w", err)
	}
	// Whatever the umask, the directory is the user's alone.
	if err := rt.Chmod(dir, 0o700); err != nil {
		_ = rt.Remove(dir, true)
		return "", fmt.Errorf("creating a private directory: %w", err)
	}
	return dir, nil
}

// Close closes everything in the scope, the last opened first, and
// returns what failed. Closing again does nothing.
func (s *Scope) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	closers := s.closers
	s.closers = nil
	s.mu.Unlock()

	var errs []error
	for i := len(closers) - 1; i >= 0; i-- {
		if err := closers[i](); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Scope) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

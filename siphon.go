// Package siphon is a library for moving databases around: transferring
// between databases, backing up and restoring, and running SQL, for any
// engine it is given.
//
// Operations take explicit values (engine.Target and request structs) and
// return typed results. They never read configuration files and never
// print. Engines are passed in (Options.Engines), and so is the Connector
// that turns a Target into a Link: the library never holds a password the
// connector did not hand to it.
//
// Things to keep true:
//
//   - A request is checked whole before anything is connected to, against the
//     engine's Caps and the targets' policies (check.go). What an engine
//     cannot do is refused, never ignored.
//   - Preparing writes nothing: no database, file or directory. What Run will
//     make first is in the job's Pending. Preparing never opens a database
//     file that is missing, as opening it would make it; one that is read
//     must exist.
//   - A job runs once (ErrJobUsed).
//   - A Guard is asked once, while preparing, about every table anything of
//     which moves, after the selection is resolved and before anything is
//     planned or a destination opened. A unit of a backup that names no table
//     counts as all of them.
//   - That a query is read-only rests on its engine: on the server's own
//     read-only mode, and on refusing statements that could leave it.
//     internal/sqlclass only turns away what plainly writes before connecting.
//   - Client programs are found through Options.LookPath and a target's
//     Tools. One that is missing is a notice when preparing and
//     ErrToolNotFound when running.
//   - A restore verifies every file of the backup before it connects to
//     anything, and again when it runs, since a dry run or an approval may
//     come between.
//   - Whoever makes a backup needs public keys alone. The private ones are asked
//     for (Options.Identities) when an encrypted backup is read, and not before.
//   - A recovery backup that fails stops its transfer before anything is
//     written. It reads over the connection the transfer already has.
package siphon

import (
	"context"
	"errors"
	"fmt"

	"filippo.io/age"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/proc"
)

// Client runs siphon operations. All of its I/O goes through its Runtime.
type Client struct {
	rt        *toolkit.Runtime
	engines   map[engine.Kind]engine.Engine
	connector engine.Connector
	lookPath  proc.LookFunc
	// identities is never nil.
	identities func(context.Context) ([]age.Identity, error)
}

// Options configures a Client.
type Options struct {
	// Runtime carries the filesystem, environment, clock and streams. A
	// default OS-backed runtime is made when it is nil.
	Runtime *toolkit.Runtime
	// Engines are the engines the client can work with, one per kind.
	Engines []engine.Engine
	// Connector reaches targets: connect.Direct, or the caller's own.
	Connector engine.Connector
	// LookPath finds a client program by its name. Nil looks on the
	// runtime's PATH.
	LookPath func(name string) (string, error)
	// Identities gives the private keys that encrypted backups are opened with.
	// It is called when an operation reads a backup that is encrypted, once for
	// each. Nil is none: such a backup is then ErrNeedsKey.
	Identities func(context.Context) ([]age.Identity, error)
}

// New makes a Client.
func New(opts Options) (*Client, error) {
	rt := opts.Runtime
	if rt == nil {
		var err error
		if rt, err = toolkit.NewRuntime(); err != nil {
			return nil, fmt.Errorf("creating runtime: %w", err)
		}
	}
	if err := rt.Validate(); err != nil {
		return nil, fmt.Errorf("invalid runtime: %w", err)
	}
	if opts.Connector == nil {
		return nil, errors.New("siphon: a client needs a connector")
	}
	look := opts.LookPath
	if look == nil {
		look = proc.LookPath(rt)
	}
	identities := opts.Identities
	if identities == nil {
		identities = func(context.Context) ([]age.Identity, error) { return nil, nil }
	}
	c := &Client{rt: rt, engines: map[engine.Kind]engine.Engine{}, connector: opts.Connector, lookPath: look, identities: identities}
	for _, e := range opts.Engines {
		if e == nil {
			return nil, errors.New("siphon: a nil engine")
		}
		if _, dup := c.engines[e.Kind()]; dup {
			return nil, fmt.Errorf("siphon: two engines of kind %s", e.Kind())
		}
		c.engines[e.Kind()] = e
	}
	return c, nil
}

// Runtime returns the runtime the client was built with.
func (c *Client) Runtime() *toolkit.Runtime { return c.rt }

// Engine returns the client's engine of kind k.
func (c *Client) Engine(k engine.Kind) (engine.Engine, error) {
	e, ok := c.engines[k]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownEngine, k)
	}
	return e, nil
}

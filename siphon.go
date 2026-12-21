// Package siphon is a library for moving databases around: transferring
// between databases, and running SQL, for any engine it is given.
//
// Operations take explicit values (engine.Target and request structs) and
// return typed results. They never read configuration files and never
// print. Engines are passed in (Options.Engines), and so is the Connector
// that turns a Target into a Link: the library never holds a password the
// connector did not hand to it.
package siphon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/proc"
)

// Client runs siphon operations. All of its I/O goes through its Runtime.
type Client struct {
	rt        *toolkit.Runtime
	engines   map[engine.Kind]engine.Engine
	connector engine.Connector
	lookPath  proc.LookFunc
}

// Options configures a Client.
type Options struct {
	// Runtime carries the filesystem, environment, clock and streams. A
	// default OS-backed runtime is made when it is nil.
	Runtime *toolkit.Runtime
	// Engines are the engines the client can work with, one per kind.
	Engines []engine.Engine
	// Connector reaches targets: the direct connector, or the agent's.
	Connector engine.Connector
	// LookPath finds a client program by its name. Nil looks on the PATH of
	// the runtime's process.
	LookPath func(name string) (string, error)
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
	c := &Client{rt: rt, engines: map[engine.Kind]engine.Engine{}, connector: opts.Connector, lookPath: opts.LookPath}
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

// prepareTarget checks a target against its engine before anything
// connects, and fills in what the engine decides: the default port.
func (c *Client) prepareTarget(t engine.Target) (engine.Target, engine.Engine, error) {
	e, err := c.Engine(t.Kind)
	if err != nil {
		return t, nil, err
	}
	caps := e.Caps()
	if t.Address.Port == 0 && t.Address.Host != "" && caps.DefaultPort != 0 {
		t.Address.Port = caps.DefaultPort
	}
	if !t.Via.IsZero() && !caps.Network {
		return t, nil, fmt.Errorf("%w: a %s database is a file and cannot be reached through an SSH host", engine.ErrUnsupported, t.Kind)
	}
	if t.Database != "" && !t.Policy.AllowsDatabase(t.Database) {
		return t, nil, notAllowed(t, t.Database)
	}
	return t, e, nil
}

// ToolAliaser is implemented by an engine whose client programs also go by
// other names, tried in order when the canonical one (engine.ToolCall.Tool)
// is not installed and no override names it: MariaDB's mariadb-dump was
// mysqldump. It is optional; the library asks an engine for it with a type
// assertion.
type ToolAliaser interface {
	ToolAliases(tool string) []string
}

// findTool finds e's client program tool, overrides first (a target's
// Tools), then on the client's lookup, by its own name and then its
// aliases.
func (c *Client) findTool(e engine.Engine, tool string, overrides map[string]string) (string, error) {
	var aliases []string
	if a, ok := e.(ToolAliaser); ok {
		aliases = a.ToolAliases(tool)
	}
	return proc.Find(tool, aliases, overrides, c.lookPath)
}

// prepareSource is prepareTarget for a database that is read. One that is
// a file must be there already: opening a file that is not makes an empty
// database of it, and a mistyped path would read as an empty database.
func (c *Client) prepareSource(t engine.Target) (engine.Target, engine.Engine, error) {
	t, e, err := c.prepareTarget(t)
	if err != nil {
		return t, nil, err
	}
	if err := c.requireFile(t, e.Caps()); err != nil {
		return t, nil, err
	}
	return t, e, nil
}

// requireFile refuses a target whose database is a file that does not
// exist. A server's database is looked for once connected.
func (c *Client) requireFile(t engine.Target, caps engine.Caps) error {
	if caps.Servers || t.Address.Path == "" {
		return nil
	}
	if _, err := c.rt.Stat(t.Address.Path, true); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s has no database file %s", ErrNoSuchDatabase, t.Label(), t.Address.Path)
	} else if err != nil {
		return err
	}
	return nil
}

// samePath reports whether two paths of the runtime name one file: spelt
// alike once cleaned, alike on the host, or, when both exist, one file
// reached by a link.
func (c *Client) samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	hostA, errA := c.rt.HostPath(a)
	hostB, errB := c.rt.HostPath(b)
	if errA == nil && errB == nil && hostA == hostB {
		return true
	}
	infoA, errA := c.rt.Stat(a, true)
	infoB, errB := c.rt.Stat(b, true)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

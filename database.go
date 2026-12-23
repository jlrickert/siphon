package siphon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/scope"
)

// sameDatabase reports whether two targets plainly name one database. The
// same address behind an SSH host is another server.
func sameDatabase(a, b engine.Target) bool {
	if a.Kind != b.Kind || a.Database != b.Database || a.Via != b.Via {
		return false
	}
	if a.Address.Path != "" || b.Address.Path != "" {
		return filepath.Clean(a.Address.Path) == filepath.Clean(b.Address.Path)
	}
	return a.Address == b.Address
}

// destination is a database about to be written to, looked at without
// writing anything.
type destination struct {
	target engine.Target
	engine engine.Engine
	need   engine.Need
	// server is a session on the destination's server, kept to make the
	// database when it is missing; nil otherwise.
	server engine.Session
	// session and link reach the database; session is nil while the
	// database is missing.
	session engine.Session
	link    engine.Link
	// access is how the client programs reach it.
	access engine.ToolAccess
	// inventory is what it holds; empty while it is missing.
	inventory *engine.Inventory
	// missing: the database does not exist yet, and is to be made.
	missing bool
}

// openDestination looks at the database t names, to be written to. A
// database that does not exist is ErrNoSuchDatabase, unless create is set
// and the engine can make one: it is then made by create, when the move
// runs. An engine whose databases are files makes a missing one whether or
// not create is set, as the file is the database the target names.
func (c *Client) openDestination(ctx context.Context, sc *scope.Scope, e engine.Engine, t engine.Target, create bool, purpose string) (*destination, error) {
	caps := e.Caps()
	d := &destination{
		target: t, engine: e,
		need: engine.Need{Database: t.Database, Tools: true, ToolSocket: e.ToolSocket(t.Address.Port), Purpose: purpose},
	}

	exists := true
	if caps.Servers {
		var err error
		if exists, err = c.lookForDatabase(ctx, sc, e, d, create); err != nil {
			return nil, err
		}
	} else if t.Address.Path != "" {
		if _, err := c.rt.Stat(t.Address.Path, true); errors.Is(err, fs.ErrNotExist) {
			exists = false
		} else if err != nil {
			return nil, err
		}
	}
	if !exists {
		if !caps.CreateDatabase || (caps.Servers && !create) {
			hint := ""
			if caps.CreateDatabase {
				hint = " (it can be created)"
			}
			return nil, fmt.Errorf("%w: %s has no database %s%s", ErrNoSuchDatabase, t.Label(), databaseName(t), hint)
		}
		d.missing = true
		d.inventory = &engine.Inventory{}
		if d.link == nil {
			// A file: the link reaches where it will be, and nothing opens it
			// until the move runs.
			link, err := sc.Link(ctx, c.connector, t, d.need)
			if err != nil {
				return nil, err
			}
			d.link = link
		}
		d.access = d.link.Tools()
		d.access.Database = t.Database
		return d, nil
	}

	session, link, err := c.open(ctx, sc, e, t, d.need)
	if err != nil {
		return nil, err
	}
	d.session, d.link, d.access = session, link, link.Tools()
	if d.inventory, err = session.Inventory(ctx); err != nil {
		return nil, err
	}
	return d, nil
}

// lookForDatabase asks d's server whether d's database is there. The
// session on the server is closed at once, unless the database is missing
// and create is set: it is then kept in sc as d.server, to make the
// database with, and as d.link it serves the tools too. Without create it
// asks for no more than a list of databases needs, so an agent is asked for
// nothing the tools could use, and an SSH host serves the tools no socket.
func (c *Client) lookForDatabase(ctx context.Context, sc *scope.Scope, e engine.Engine, d *destination, create bool) (bool, error) {
	need := engine.Need{Purpose: d.need.Purpose}
	if create {
		need.Tools, need.ToolSocket = true, d.need.ToolSocket
	}
	check := scope.New(c.rt)
	server, link, err := c.open(ctx, check, e, d.target, need)
	if err != nil {
		_ = check.Close()
		return false, err
	}
	databases, err := server.Databases(ctx)
	if err != nil {
		_ = check.Close()
		return false, err
	}
	for _, db := range databases {
		if db.Name == d.target.Database {
			// Only listed: what closing it says changes nothing.
			_ = check.Close()
			return true, nil
		}
	}
	if !create {
		_ = check.Close()
		return false, nil
	}
	if err := sc.Add(check.Close); err != nil {
		return false, err
	}
	d.server, d.link = server, link
	return false, nil
}

// databaseName names t's database in messages.
func databaseName(t engine.Target) string {
	if t.Database != "" {
		return t.Database
	}
	return t.Address.Path
}

// create makes the missing database, like the database like describes
// where the engine can, and opens it. It returns what the engine could not
// keep, after a notice of its own that the database was made.
func (d *destination) create(ctx context.Context, c *Client, sc *scope.Scope, like engine.Database) ([]engine.Notice, error) {
	notices := []engine.Notice{{
		Code: NoticeCreatedDatabase, Subject: databaseName(d.target),
		Text: fmt.Sprintf("created database %s on %s", databaseName(d.target), d.target.Label()),
	}}
	if d.server != nil {
		like.Name = d.target.Database
		kept, err := d.server.CreateDatabase(ctx, like)
		if err != nil {
			return nil, err
		}
		notices = append(notices, kept...)
	}
	// A file engine makes its file when a session opens it.
	session, link, err := c.open(ctx, sc, d.engine, d.target, d.need)
	if err != nil {
		return nil, err
	}
	d.session, d.link, d.access, d.missing = session, link, link.Tools(), false
	return notices, nil
}

// requireTables refuses a move of rows into a destination that lacks a
// table it would fill.
func (d *destination) requireTables(spec engine.Spec) error {
	has := map[string]bool{}
	for _, table := range d.inventory.Tables {
		has[table.String()] = true
	}
	var missing []string
	for _, work := range spec.Tables {
		if !has[work.Table.String()] {
			missing = append(missing, work.Table.String())
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: only rows move, and %s has no table %v to put them in", ErrNoSuchObject, d.target.Label(), missing)
	}
	return nil
}

// describeDatabase returns how session's server describes the database
// named, or an empty description when it cannot tell.
func describeDatabase(ctx context.Context, session engine.Session, name string) engine.Database {
	databases, err := session.Databases(ctx)
	if err != nil {
		return engine.Database{}
	}
	for _, db := range databases {
		if db.Name == name {
			return db
		}
	}
	return engine.Database{}
}

// CreateDatabase makes t's database, empty and with the server's defaults.
// One that is there is ErrDatabaseExists.
func (c *Client) CreateDatabase(ctx context.Context, t engine.Target) error {
	return opError("create", t, c.onServer(ctx, t, "create", func(server engine.Session, there bool) error {
		if there {
			return fmt.Errorf("%w: %s", ErrDatabaseExists, t.Database)
		}
		_, err := server.CreateDatabase(ctx, engine.Database{Name: t.Database})
		return err
	}))
}

// DropDatabase drops t's database and everything in it, with no copy kept.
// One the server does not list, its own among them, is ErrNoSuchDatabase.
func (c *Client) DropDatabase(ctx context.Context, t engine.Target) error {
	return opError("drop", t, c.onServer(ctx, t, "drop", func(server engine.Session, there bool) error {
		if !there {
			return fmt.Errorf("%w: %s", ErrNoSuchDatabase, t.Database)
		}
		return server.DropDatabase(ctx, t.Database)
	}))
}

// onServer calls do with a session on t's server and whether the server
// lists t's database, for something that changes which databases it has.
func (c *Client) onServer(ctx context.Context, t engine.Target, what string, do func(server engine.Session, there bool) error) error {
	t, e, err := c.prepareTarget(t)
	switch {
	case err != nil:
		return err
	case !e.Caps().Servers:
		return fmt.Errorf("%w: a %s database is a file, not one of a server", engine.ErrUnsupported, t.Kind)
	case t.Database == "":
		return fmt.Errorf("%w: %s", ErrNoDatabase, t.Label())
	case t.Policy.ReadOnly:
		return fmt.Errorf("%w: %s", ErrReadOnly, t.Label())
	}
	sc := scope.New(c.rt)
	defer func() { _ = sc.Close() }()
	server, _, err := c.open(ctx, sc, e, t, engine.Need{Purpose: what + " " + t.Label()})
	if err != nil {
		return err
	}
	all, err := server.Databases(ctx)
	if err != nil {
		return err
	}
	return do(server, slices.ContainsFunc(all, func(db engine.Database) bool { return db.Name == t.Database }))
}

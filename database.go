package siphon

import (
	"context"
	"fmt"
	"slices"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/scope"
)

// CreateDatabase makes t's database, empty and with the server's defaults.
// One that is there is ErrDatabaseExists.
func (c *Client) CreateDatabase(ctx context.Context, t engine.Target) error {
	return opError("create", t, c.onServer(ctx, t, func(server engine.Session, there bool) error {
		if there {
			return fmt.Errorf("%w: %s", ErrDatabaseExists, t.Database)
		}
		_, err := server.CreateDatabase(ctx, engine.Database{Name: t.Database})
		return err
	}))
}

// DropDatabase drops t's database and everything in it, with no copy kept.
// One the server does not list, its own among them, is ErrNoSuchDatabase.
// It puts nobody out who is connected.
func (c *Client) DropDatabase(ctx context.Context, t engine.Target) error {
	return opError("drop", t, c.onServer(ctx, t, func(server engine.Session, there bool) error {
		if !there {
			return fmt.Errorf("%w: %s", ErrNoSuchDatabase, t.Database)
		}
		return server.DropDatabase(ctx, t.Database)
	}))
}

// onServer calls do with a session on t's server and whether the server
// lists t's database, for something that changes which databases it has.
func (c *Client) onServer(ctx context.Context, t engine.Target, do func(server engine.Session, there bool) error) error {
	t, e, err := c.prepareTarget(t)
	switch {
	case err != nil:
		return err
	case !e.Caps().Servers:
		return fmt.Errorf("%w: a %s database is a file, not one of a server", engine.ErrUnsupported, t.Kind)
	case t.Policy.ReadOnly:
		return fmt.Errorf("%w: %s", ErrReadOnly, t.Label())
	}
	if err := requireDatabase(t, e.Caps()); err != nil {
		return err
	}
	sc := &scope.Scope{}
	defer func() { _ = sc.Close() }()
	server, _, err := c.open(ctx, sc, e, t, engine.Need{})
	if err != nil {
		return err
	}
	all, err := server.Databases(ctx)
	if err != nil {
		return err
	}
	return do(server, slices.ContainsFunc(all, func(db engine.Database) bool { return db.Name == t.Database }))
}

// describeDatabase returns how session's server describes the database
// named, or an empty description when it cannot tell.
func describeDatabase(ctx context.Context, session engine.Session, name string) engine.Database {
	databases, err := session.Databases(ctx)
	if err != nil {
		return engine.Database{}
	}
	i := slices.IndexFunc(databases, func(db engine.Database) bool { return db.Name == name })
	if i < 0 {
		return engine.Database{}
	}
	return databases[i]
}

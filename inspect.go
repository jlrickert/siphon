package siphon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/scope"
)

// PingResult reports a connection that worked.
type PingResult struct {
	Target  string
	Engine  engine.Kind
	Version string
	Elapsed time.Duration
	// Via is the SSH host the target was reached through, if any.
	Via string
}

// Ping connects to t, through its SSH host when it has one, and reports
// the server's version. A target on a server without a database pings the
// server.
func (c *Client) Ping(ctx context.Context, t engine.Target) (*PingResult, error) {
	start := c.rt.Clock().Now()
	result, err := c.ping(ctx, t)
	if err != nil {
		return nil, opError("ping", t, err)
	}
	result.Elapsed = c.rt.Clock().Now().Sub(start)
	return result, nil
}

func (c *Client) ping(ctx context.Context, t engine.Target) (*PingResult, error) {
	t, e, err := c.prepareSource(t)
	if err != nil {
		return nil, err
	}
	sc := &scope.Scope{}
	defer func() { _ = sc.Close() }()
	session, _, err := c.open(ctx, sc, e, t, engine.Need{Database: t.Database})
	if err != nil {
		return nil, err
	}
	version, err := session.Version(ctx)
	if err != nil {
		return nil, err
	}
	return &PingResult{Target: t.Label(), Engine: t.Kind, Version: version, Via: t.Via.Host}, nil
}

// open connects to t and opens a session in need.Database.
func (c *Client) open(ctx context.Context, sc *scope.Scope, e engine.Engine, t engine.Target, need engine.Need) (engine.Session, engine.Link, error) {
	link, err := sc.Link(ctx, c.connector, t, need)
	if err != nil {
		return nil, nil, err
	}
	session, err := c.session(ctx, sc, e, link, need.Database)
	return session, link, err
}

// session opens a session in database over link. A failure carries what the
// link's carrier said, when the error would otherwise only say the
// connection dropped.
func (c *Client) session(ctx context.Context, sc *scope.Scope, e engine.Engine, link engine.Link, database string) (engine.Session, error) {
	session, err := sc.Session(ctx, e, link, database)
	if err != nil {
		if diagnostic := link.Diagnostic(); diagnostic != "" && !strings.Contains(err.Error(), diagnostic) {
			err = fmt.Errorf("%w (connection: %s)", err, diagnostic)
		}
		return nil, err
	}
	return session, nil
}

// Inspection is what a database holds, or which databases a server holds.
type Inspection struct {
	Target  string      `json:"target"`
	Engine  engine.Kind `json:"engine"`
	Version string      `json:"version"`
	// Database is the database inspected; empty for a server.
	Database string `json:"database,omitempty"`
	// Databases are a server's databases that the target may use.
	Databases []engine.Database `json:"databases,omitempty"`
	// Inventory is what the database holds; nil for a server.
	Inventory *engine.Inventory `json:"inventory,omitempty"`
}

// Inspect lists what t's database holds, or, for a server without a
// database, the databases on it that t may use.
func (c *Client) Inspect(ctx context.Context, t engine.Target) (*Inspection, error) {
	result, err := c.inspect(ctx, t)
	return result, opError("inspect", t, err)
}

func (c *Client) inspect(ctx context.Context, t engine.Target) (*Inspection, error) {
	t, e, err := c.prepareSource(t)
	if err != nil {
		return nil, err
	}
	sc := &scope.Scope{}
	defer func() { _ = sc.Close() }()
	session, _, err := c.open(ctx, sc, e, t, engine.Need{Database: t.Database})
	if err != nil {
		return nil, err
	}
	version, err := session.Version(ctx)
	if err != nil {
		return nil, err
	}
	result := &Inspection{Target: t.Label(), Engine: t.Kind, Version: version, Database: t.Database}
	if e.Caps().Servers && t.Database == "" {
		all, err := session.Databases(ctx)
		if err != nil {
			return nil, err
		}
		result.Databases = []engine.Database{}
		for _, db := range all {
			if t.Policy.AllowsDatabase(db.Name) {
				result.Databases = append(result.Databases, db)
			}
		}
		return result, nil
	}
	if result.Inventory, err = session.Inventory(ctx, engine.InventoryOptions{Sizes: true}); err != nil {
		return nil, err
	}
	if result.Database == "" {
		result.Database = t.Address.Path
	}
	return result, nil
}

package siphon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/job"
	"github.com/jlrickert/siphon/internal/scope"
)

// destination is a database about to be written to, looked at without
// writing anything.
type destination struct {
	target engine.Target
	engine engine.Engine
	// link reaches the database, also while it does not exist: the client
	// programs load through it once it does.
	link engine.Link
	// session is on the database; nil while it is missing.
	session engine.Session
	// server is a session on the server without the database, there only to
	// make the database when it is missing.
	server engine.Session
	// inventory is what the database holds; empty while it is missing.
	inventory *engine.Inventory
	// missing: the database does not exist yet, and create makes it.
	missing bool

	loader *engine.Loader
	tools  *toolbox
}

// openDestination looks at the database t names, to be written to, and plans
// the load into it. The database is opened at once, over the only
// connection an existing one needs. One that does not exist is
// ErrNoSuchDatabase, unless make is set and the engine can make it: create
// then does, when the move runs. An engine whose databases are files makes a
// missing one whether or not make is set, as the file is the database the
// target names.
func (c *Client) openDestination(ctx context.Context, sc *scope.Scope, e engine.Engine, t engine.Target, make bool) (*destination, error) {
	caps := e.Caps()
	d := &destination{target: t, engine: e, inventory: &engine.Inventory{}, tools: c.newToolbox(t)}
	if !caps.Servers {
		// Opening a file that is not there would make it.
		if _, err := c.rt.Stat(t.Address.Path, true); errors.Is(err, fs.ErrNotExist) {
			d.missing = true
		} else if err != nil {
			return nil, err
		}
	}
	var err error
	if d.link, err = sc.Link(ctx, c.connector, t, needTools(e, t)); err != nil {
		return nil, err
	}
	if !d.missing {
		d.session, err = c.session(ctx, sc, e, d.link, t.Database)
		if d.missing = caps.Servers && errors.Is(err, ErrNoSuchDatabase); err != nil && !d.missing {
			return nil, err
		}
	}
	switch {
	case !d.missing:
		if err := d.look(ctx); err != nil {
			return nil, err
		}
	case !caps.CreateDatabase:
		return nil, fmt.Errorf("%w: %s has no database %s", ErrNoSuchDatabase, t.Label(), databaseName(t))
	case caps.Servers && !make:
		return nil, fmt.Errorf("%w: %s has no database %s (it can be created)", ErrNoSuchDatabase, t.Label(), databaseName(t))
	case caps.Servers:
		if d.server, _, err = c.open(ctx, sc, e, t, engine.Need{}); err != nil {
			return nil, err
		}
	}
	if d.loader, err = e.Planner().Loader(d.link.Tools()); err != nil {
		return nil, err
	}
	d.tools.find(d.loader.Call)
	return d, nil
}

// look reads what the database holds.
func (d *destination) look(ctx context.Context) error {
	inventory, err := d.session.Inventory(ctx, engine.InventoryOptions{})
	if err != nil {
		return err
	}
	d.inventory = inventory
	return nil
}

// notices are what planning the load had to say.
func (d *destination) notices() []engine.Notice {
	return append(slices.Clone(d.loader.Notices), d.tools.notices...)
}

// pending is what must be done before anything loads.
func (d *destination) pending() []Action {
	if !d.missing {
		return nil
	}
	name := databaseName(d.target)
	return []Action{{
		Kind: ActionCreateDatabase, Subject: name,
		Text: fmt.Sprintf("database %s does not exist on %s and will be created", name, d.target.Label()),
	}}
}

// sink is where a plan's steps load into the database.
func (d *destination) sink() job.Load {
	return job.Load{
		Call: d.loader.Call, Path: d.tools.paths[d.loader.Call.Tool],
		Onward: d.loader.Onward, Refused: d.loader.Refused,
	}
}

// create makes the database when it is missing, like the database like
// describes where the engine can. It returns that it did, and what the
// engine could not keep.
func (d *destination) create(ctx context.Context, c *Client, sc *scope.Scope, like engine.Database) ([]engine.Notice, error) {
	if !d.missing {
		return nil, nil
	}
	name := databaseName(d.target)
	if d.server == nil {
		// It was not there when it was looked for. A server refuses to make
		// a database twice; opening a file would not.
		if _, err := c.rt.Stat(d.target.Address.Path, true); err == nil {
			return nil, fmt.Errorf("%w: %s did not exist, and does now", ErrDestinationChanged, name)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	notices := []engine.Notice{{
		Code: NoticeCreatedDatabase, Subject: name, Text: fmt.Sprintf("created database %s on %s", name, d.target.Label()),
	}}
	var err error
	if d.server != nil {
		var lost []engine.Notice
		like.Name = d.target.Database
		lost, err = d.server.CreateDatabase(ctx, like)
		notices = append(notices, lost...)
	} else {
		// A file engine makes its file when a session opens it.
		d.session, err = c.session(ctx, sc, d.engine, d.link, d.target.Database)
	}
	if err != nil {
		return nil, fmt.Errorf("creating %s: %w", name, err)
	}
	d.missing = false
	return notices, nil
}

// obstacles asks the database written to what it would refuse of spec, read
// by from (nil for a backup). What blocks is an error, unless goOn is set;
// the rest, and with goOn all of it, is said.
func (d *destination) obstacles(ctx context.Context, from engine.Session, spec engine.Spec, goOn bool) ([]engine.Notice, error) {
	session := d.session
	if session == nil {
		session = d.server
	}
	asks, ok := session.(engine.LoadChecker)
	if !ok {
		return nil, nil
	}
	found, err := asks.CheckLoad(ctx, from, spec)
	if err != nil {
		return nil, err
	}
	var notices []engine.Notice
	for _, o := range found {
		if o.Blocks && !goOn {
			return nil, fmt.Errorf("%w: %s", ErrWouldRefuse, o.Text)
		}
		notices = append(notices, o.Notice)
	}
	return notices, nil
}

// requireTables refuses a move of rows into a destination that lacks a
// table it would fill.
func (d *destination) requireTables(spec engine.Spec) error {
	var missing []string
	for _, work := range spec.Tables {
		if !slices.ContainsFunc(d.inventory.Tables, func(t engine.Table) bool { return t.Object == work.Table.Object }) {
			missing = append(missing, work.Table.String())
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: only rows move, and %s has no table %v to put them in", ErrNoSuchObject, d.target.Label(), missing)
	}
	return nil
}

// requireWhole refuses to replace a table without some of its partitions or
// children: they go with it, and what was left out of the move is lost. held
// is what the source holds; what only the destination has is replaced with
// the table it is part of.
//
// A move of rows alone empties a table without those the source knows are part
// of it, so only one that is not part of it there is refused.
func (d *destination) requireWhole(spec engine.Spec, held *engine.Inventory) error {
	moved := map[engine.Object]bool{}
	for _, work := range spec.Tables {
		moved[work.Table.Object] = true
	}
	left := map[engine.Object][]engine.Object{}
	for _, table := range held.Tables {
		if !moved[table.Object] {
			left[table.Object] = append([]engine.Object{}, table.Parents...)
		}
	}
	for _, table := range d.inventory.Tables {
		parents, isLeft := left[table.Object]
		if !isLeft {
			continue
		}
		for _, parent := range table.Parents {
			switch known := slices.Contains(parents, parent); {
			case !moved[parent], known && !spec.Content.Structure():
			case known:
				return fmt.Errorf("%w: %s is left out, but it is part of %s, which is replaced; leave that out too, or move only rows",
					ErrPartLeftOut, table.Object, parent)
			default:
				return fmt.Errorf("%w: %s is left out, but at %s it is part of %s, which is replaced; leave that out too",
					ErrPartLeftOut, table.Object, d.target.Label(), parent)
			}
		}
	}
	return nil
}

// requireHeld refuses to replace a table with a backup's when the destination
// has partitions or children of it that are not restored with it: they would go
// with it, and nothing holds a copy.
func (d *destination) requireHeld(restored []engine.Object) error {
	for _, table := range d.inventory.Tables {
		if slices.Contains(restored, table.Object) {
			continue
		}
		for _, parent := range table.Parents {
			if slices.Contains(restored, parent) {
				return fmt.Errorf("%w: %s at %s is part of %s, which is replaced, and the restore does not bring it back; detach or drop it first",
					ErrPartLeftOut, table.Object, d.target.Label(), parent)
			}
		}
	}
	return nil
}

// databaseName names t's database in messages.
func databaseName(t engine.Target) string {
	if t.Database != "" {
		return t.Database
	}
	return t.Address.Path
}

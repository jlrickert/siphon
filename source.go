package siphon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/scope"
)

// reading is what of a source is read, and how: the part of a request that a
// transfer and a backup have in common.
type reading struct {
	selection   Selection
	rows        Rows
	content     engine.Content
	read        engine.Read
	keepDefiner bool
	guard       Guard
	skipBroken  bool
}

// source is a database open to be read, what of it is chosen, and, once
// planned, the plan that reads it. Transfers and backups read a source the
// same way; only where its streams go differs.
type source struct {
	target    engine.Target
	engine    engine.Engine
	session   engine.Session
	link      engine.Link
	version   string
	inventory *engine.Inventory
	spec      engine.Spec
	// notices are what choosing the objects and planning had to say.
	notices []engine.Notice

	// Set by planSource.
	plan  *engine.DumpPlan
	tools *toolbox
}

// openSource connects to the database from names, to read it, and chooses
// from its inventory what r takes. The guard is asked about it at once.
func (c *Client) openSource(ctx context.Context, sc *scope.Scope, e engine.Engine, from engine.Target, r reading) (*source, error) {
	session, link, err := c.open(ctx, sc, e, from, needTools(e, from))
	if err != nil {
		return nil, err
	}
	inventory, err := session.Inventory(ctx, engine.InventoryOptions{})
	if err != nil {
		return nil, err
	}
	src, err := newSource(ctx, e, from, session, link, inventory, r)
	if err != nil {
		return nil, err
	}
	return src, r.guard.checkSource(src)
}

// newSource chooses what r takes from a database already open.
func newSource(ctx context.Context, e engine.Engine, from engine.Target, session engine.Session, link engine.Link, inventory *engine.Inventory, r reading) (*source, error) {
	spec, notices, err := resolveSpec(inventory, r.selection, r.rows, r.content, e.Caps())
	if err != nil {
		return nil, err
	}
	spec.Read, spec.KeepDefiner = r.read, r.keepDefiner
	if r.skipBroken {
		left, err := leaveBroken(ctx, session, &spec)
		if err != nil {
			return nil, err
		}
		notices = append(notices, left...)
	}
	version, err := session.Version(ctx)
	if err != nil {
		return nil, err
	}
	return &source{
		target: from, engine: e, session: session, link: link, version: version,
		inventory: inventory, spec: spec, notices: notices,
	}, nil
}

// leaveBroken takes the views that no longer work out of spec, and says so.
func leaveBroken(ctx context.Context, session engine.Session, spec *engine.Spec) ([]engine.Notice, error) {
	asks, ok := session.(engine.BrokenViews)
	if !ok || len(spec.Views) == 0 {
		return nil, nil
	}
	broken, err := asks.BrokenViews(ctx, spec.Views)
	if err != nil || len(broken) == 0 {
		return nil, err
	}
	spec.Views = slices.DeleteFunc(slices.Clone(spec.Views), func(v engine.Object) bool {
		return slices.ContainsFunc(broken, func(b engine.BrokenView) bool { return b.Object == v })
	})
	names, why := make([]string, len(broken)), make([]string, len(broken))
	for i, v := range broken {
		names[i], why[i] = v.String(), v.String()+" ("+v.Why+")"
	}
	return []engine.Notice{{Code: NoticeBrokenViews, Subject: strings.Join(names, ", "),
		Text: "these views no longer work where they are, and are left out: " + strings.Join(why, ", ")}}, nil
}

// planSource gathers the facts the planner needs, plans reading the source,
// and finds the programs the plan runs.
func (c *Client) planSource(ctx context.Context, src *source) error {
	facts, err := src.session.Facts(ctx, src.spec)
	if err != nil {
		return err
	}
	if src.plan, err = src.engine.Planner().Dump(src.spec, facts, src.link.Tools()); errors.Is(err, engine.ErrInvalidFilter) {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	} else if err != nil {
		return err
	}
	src.notices = append(src.notices, src.plan.Notices...)
	src.tools = c.newToolbox(src.target)
	for _, step := range src.plan.Steps {
		if path, isNew := src.tools.find(step.Dump); path != "" && isNew {
			src.notices = append(src.notices, c.checkTool(ctx, src.engine, step.Dump, path, src.version)...)
		}
	}
	src.notices = append(src.notices, src.tools.notices...)
	return nil
}

// triggerTables are the tables the chosen triggers of src are on, in the
// inventory's order.
func (src *source) triggerTables() []engine.Table {
	return slices.DeleteFunc(slices.Clone(src.inventory.Tables), func(t engine.Table) bool {
		return !slices.ContainsFunc(src.spec.Triggers, func(trigger engine.Trigger) bool { return trigger.Table == t.Object })
	})
}

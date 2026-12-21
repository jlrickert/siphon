package siphon

import (
	"context"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/scope"
)

// source is a database open to be read, what of it is chosen, and, once
// planned, the plan that reads it. Transfers and backups read a source the
// same way; only where its streams go differs.
type source struct {
	target    engine.Target
	engine    engine.Engine
	session   engine.Session
	link      engine.Link
	inventory *engine.Inventory
	spec      engine.Spec
	// notices are what choosing the objects had to say.
	notices []engine.Notice

	// Set by plan.
	plan *engine.DumpPlan
	// dumps are the dump programs' executables, by canonical name.
	dumps map[string]string
	// planNotices are the plan's notices, and one for each program that is
	// missing; toolErr is the first such program's error, for Run.
	planNotices []engine.Notice
	toolErr     error
}

// openSource connects to the database from names, to read it, and chooses
// from its inventory what sel and rows take.
func (c *Client) openSource(ctx context.Context, sc *scope.Scope, e engine.Engine, from engine.Target, need engine.Need, sel Selection, rows Rows, content engine.Content, read engine.Read, keepDefiner bool) (*source, error) {
	session, link, err := c.open(ctx, sc, e, from, need)
	if err != nil {
		return nil, err
	}
	inventory, err := session.Inventory(ctx)
	if err != nil {
		return nil, err
	}
	return newSource(e, from, session, link, inventory, sel, rows, content, read, keepDefiner)
}

// newSource chooses what sel and rows take from a database already open.
func newSource(e engine.Engine, from engine.Target, session engine.Session, link engine.Link, inventory *engine.Inventory, sel Selection, rows Rows, content engine.Content, read engine.Read, keepDefiner bool) (*source, error) {
	spec, notices, err := resolveSpec(inventory, sel, rows, content, e.Caps())
	if err != nil {
		return nil, err
	}
	spec.Read, spec.KeepDefiner = read, keepDefiner
	return &source{
		target: from, engine: e, session: session, link: link, inventory: inventory, spec: spec, notices: notices,
	}, nil
}

// plan gathers the facts the planner needs, plans reading the source, and
// finds the programs the plan runs. Programs are found last, so a plan can
// be shown where they are not installed; running it then fails.
func (c *Client) planSource(ctx context.Context, src *source) error {
	facts, err := src.session.Facts(ctx, src.spec)
	if err != nil {
		return err
	}
	if src.plan, err = src.engine.Planner().Dump(src.spec, facts, src.link.Tools()); err != nil {
		return err
	}
	src.planNotices = append(src.planNotices, src.plan.Notices...)
	src.dumps = map[string]string{}
	for _, step := range src.plan.Steps {
		if tool := step.Dump.Tool; tool != "" && src.dumps[tool] == "" {
			path, err := c.findTool(src.engine, tool, src.target.Tools)
			if err != nil {
				src.toolMissing(tool, err)
				continue
			}
			src.dumps[tool] = path
		}
	}
	return nil
}

func (src *source) toolMissing(tool string, err error) {
	for _, n := range src.planNotices {
		if n.Code == NoticeToolMissing && n.Subject == tool {
			return
		}
	}
	if src.toolErr == nil {
		src.toolErr = err
	}
	src.planNotices = append(src.planNotices, toolMissingNotice(tool, err))
}

func toolMissingNotice(tool string, err error) engine.Notice {
	return engine.Notice{Code: NoticeToolMissing, Subject: tool, Text: err.Error()}
}

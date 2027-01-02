package siphon

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/scope"
)

// RecoveryPlan describes the backup a transfer takes first of what its
// destination would lose (Job.Recovery), for a dry run to show. It cannot
// be run on its own: the transfer runs it, and its connections are the
// transfer's.
type RecoveryPlan struct {
	// Dir is the directory the backup is made in.
	Dir string
	// Steps are its plan, in the order they run; each becomes one file of
	// the backup.
	Steps   []engine.Step
	Notices []engine.Notice
	// Jobs is how many steps will run at once.
	Jobs int
}

// prepareRecovery plans the backup of what the transfer's destination would
// lose, when it would lose anything. The backup reads the destination over
// the link the transfer opened to it, so a caller's connector is asked for
// nothing again. Definers are stripped, as in any backup that does not ask
// to keep them, so whoever restores it can.
func (j *Job) prepareRecovery(ctx context.Context) error {
	dst := j.dst
	lost := losses(j.src.spec, dst.inventory, dst.engine.Caps())
	j.lost = lost
	if lost.empty() {
		return nil
	}
	src, err := newSource(ctx, dst.engine, dst.target, dst.session, dst.link, dst.inventory, reading{selection: lost, skipBroken: true})
	if err != nil {
		return err
	}
	// The connections are the transfer's to close, so the backup's own scope
	// stays empty.
	req := BackupRequest{Dir: j.req.RecoveryDir, Jobs: j.req.Jobs, Compression: archive.Zstd, EncryptFor: j.req.EncryptFor}
	if j.recovery, err = j.c.newBackupJob(ctx, &scope.Scope{}, src, req); err != nil {
		return err
	}
	b := j.recovery
	j.Recovery = &RecoveryPlan{Dir: b.Dir, Steps: cloneSteps(b.Steps), Notices: slices.Clone(b.Notices), Jobs: b.Jobs}
	j.Pending = append(j.Pending, Action{
		Kind: ActionRecoveryBackup, Subject: b.Dir,
		Text: fmt.Sprintf("what %s holds that the transfer replaces will be backed up into %s first", j.To, b.Dir),
	})
	return nil
}

// checkRecovery refuses to run a transfer whose destination would now lose
// something else than its recovery backup was planned for.
func (j *Job) checkRecovery(ctx context.Context) error {
	if j.dst == nil || j.dst.missing || !j.req.recovers() {
		return nil
	}
	if err := j.dst.look(ctx); err != nil {
		return err
	}
	if !j.lost.equal(losses(j.src.spec, j.dst.inventory, j.dst.engine.Caps())) {
		return fmt.Errorf("%w: %s would lose something else now than its recovery backup was planned for", ErrDestinationChanged, j.To)
	}
	return nil
}

// losses is what a database that holds inv loses when spec is moved into it:
// the tables and views of the same names, with their triggers and
// partitions, the triggers of the same names, and its routines or events
// when those are replaced.
//
// Names are compared without case, as some servers do. A table can take the
// place of a view, and a view that of a table. What is backed up for
// nothing does no harm.
func losses(spec engine.Spec, inv *engine.Inventory, caps engine.Caps) exactly {
	moved := map[engine.Object]bool{}
	for _, work := range spec.Tables {
		moved[folded(work.Table.Object)] = true
	}
	for _, view := range spec.Views {
		moved[folded(view)] = true
	}
	isMoved := func(object engine.Object) bool { return moved[folded(object)] }

	lost := exactly{tables: map[engine.Object]bool{}, views: map[engine.Object]bool{}, triggers: map[engine.Trigger]bool{}}
	for _, table := range inv.Tables {
		// A partition goes, or is emptied, with the table it is part of.
		if isMoved(table.Object) || slices.ContainsFunc(table.Parents, isMoved) {
			lost.tables[table.Object] = true
		}
	}
	for _, view := range inv.Views {
		if isMoved(view) {
			lost.views[view] = true
		}
	}
	if !caps.TriggersOfTables {
		replaced := map[engine.Object]bool{}
		for _, trigger := range spec.Triggers {
			replaced[folded(trigger.Object)] = true
		}
		for _, trigger := range inv.Triggers {
			if replaced[folded(trigger.Object)] {
				lost.triggers[trigger] = true
			}
		}
	}
	lost.events = len(spec.Events) > 0 && len(inv.Events) > 0
	lost.routines = (len(spec.Routines) > 0 || spec.Others) && len(inv.Routines) > 0
	// The types its tables use are replaced with them, and no inventory lists
	// those.
	lost.routines = lost.routines || (spec.Others && !lost.empty())
	return lost
}

// folded is an object's name without case.
func folded(o engine.Object) engine.Object {
	return engine.Object{Schema: strings.ToLower(o.Schema), Name: strings.ToLower(o.Name)}
}

// recoveryEvents marks a recovery backup's events as such.
func recoveryEvents(onEvent func(engine.Event)) func(engine.Event) {
	if onEvent == nil {
		return nil
	}
	return func(e engine.Event) {
		e.Recovery = true
		onEvent(e)
	}
}

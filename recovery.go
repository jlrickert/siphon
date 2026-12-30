package siphon

import (
	"context"
	"fmt"
	"slices"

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
	lost := losses(j.src.spec, dst.inventory)
	if lost.empty() {
		return nil
	}
	src, err := newSource(ctx, dst.engine, dst.target, dst.session, dst.link, dst.inventory, reading{selection: lost})
	if err != nil {
		return err
	}
	// The connections are the transfer's to close, so the backup's own scope
	// stays empty.
	req := BackupRequest{Dir: j.req.RecoveryDir, Jobs: j.req.Jobs, Compression: archive.Zstd}
	if j.recovery, err = j.c.newBackupJob(ctx, &scope.Scope{}, src, req); err != nil {
		return err
	}
	b := j.recovery
	j.Recovery = &RecoveryPlan{Dir: b.Dir, Steps: slices.Clone(b.Steps), Notices: slices.Clone(b.Notices), Jobs: b.Jobs}
	j.Pending = append(j.Pending, Action{
		Kind: ActionRecoveryBackup, Subject: b.Dir,
		Text: fmt.Sprintf("what %s holds that the transfer replaces will be backed up into %s first", j.To, b.Dir),
	})
	return nil
}

// losses is what a database that holds inv loses when spec is moved into it:
// the tables and views of the same names, with their triggers, and its
// routines or events when those are replaced.
func losses(spec engine.Spec, inv *engine.Inventory) exactly {
	existing := map[engine.Object]bool{}
	for _, table := range inv.Tables {
		existing[table.Object] = true
	}
	for _, view := range inv.Views {
		existing[view] = true
	}
	lost := exactly{tables: map[engine.Object]bool{}, views: map[engine.Object]bool{}}
	for _, work := range spec.Tables {
		if existing[work.Table.Object] {
			lost.tables[work.Table.Object] = true
		}
	}
	for _, view := range spec.Views {
		if existing[view] {
			lost.views[view] = true
		}
	}
	lost.events = len(spec.Events) > 0 && len(inv.Events) > 0
	lost.routines = (len(spec.Routines) > 0 || spec.Others) && len(inv.Routines) > 0
	// The types its tables use are replaced with them, and no inventory lists
	// those.
	lost.routines = lost.routines || (spec.Others && !lost.empty())
	return lost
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

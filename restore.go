package siphon

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/job"
	"github.com/jlrickert/siphon/internal/scope"
)

// RestoreRequest describes a restore.
type RestoreRequest struct {
	// Dir is the backup's directory.
	Dir string
	// To is the database restored into, of the backup's engine. On a
	// server, a target without a database takes the name of the one the
	// backup was taken from.
	To engine.Target
	// CreateDatabase makes the database when it does not exist on its
	// server. Without it a missing database is ErrNoSuchDatabase. (A
	// database that is a file is made whether or not it is set.)
	CreateDatabase bool
	// Selection restores only some of the backup: nil is all of it.
	//
	// Objects keeps the units of the tables it chooses (their definitions,
	// rows and triggers). Naming tables leaves out what belongs to no one
	// table (views, routines, events) unless those are asked for with
	// IncludeYes; IncludeNo leaves a kind out. Views, routines and events
	// are each kept in a backup as a whole, so they are restored whole or
	// not at all.
	//
	// Only keeps the units of those kinds, and no tables. Its Exclude
	// leaves out the triggers of the tables it names.
	//
	// Where an engine keeps the definitions of everything together
	// (PostgreSQL), they are taken apart (engine.Divider). Views are then
	// chosen by name, as in a transfer; what uses a table that is left out
	// is made only where the destination has that, which a notice says; and
	// what the tables named need, such as their types, comes with them where
	// the destination does not have it. Only is ErrRestoreWhole for those.
	//
	// A snapshot can only be restored whole: ErrRestoreWhole.
	Selection Selection
	// Force restores into a database that is not empty. What the backup
	// holds replaces what is there of the same name. Without it such a
	// database is ErrNotEmpty. A table is not replaced while it has a
	// partition or child there that the restore does not bring back.
	Force bool
	// Jobs is how many steps load at once. Zero chooses.
	Jobs int
	// ContinueOnError carries on with the steps that can still succeed
	// after one fails.
	ContinueOnError bool
	// Guard, when set, may refuse what the selection came to.
	Guard Guard
}

// The codes of the notices a restore gives.
const (
	// NoticeBackupPartial: the backup does not hold the whole database it
	// was taken from.
	NoticeBackupPartial = "backup-partial"
	// NoticeOlderServer: the backup was taken from a newer server than the
	// one restored into.
	NoticeOlderServer = "older-server"
)

// RestoreJob is a prepared restore: what it will do, and nothing done yet.
// Preparing verified every file of the backup before it connected to
// anything, then connected to the destination only to read. Run carries it
// out; Close lets go of its connections, whether or not it ran. Not
// running it is a dry run.
type RestoreJob struct {
	// From is the backup's directory.
	From string
	To   string
	// Manifest describes the backup.
	Manifest *archive.Manifest
	// Steps are the units restored, in the order they load.
	Steps   []engine.Step
	Notices []engine.Notice
	// Pending are what Run does before loading anything.
	Pending []Action
	// Jobs is how many steps will load at once.
	Jobs int

	prepared
	c   *Client
	req RestoreRequest
	// What Run goes by, whatever a caller does to the fields above.
	jobs     int
	manifest *archive.Manifest
	units    []archive.Unit
	// identities open the units of an encrypted backup.
	identities []age.Identity
	// divided are the tables restored of a backup whose definitions are taken
	// apart, and definitions what is loaded of those, by the unit's index.
	divided     map[engine.Object]bool
	definitions map[int][]byte
	steps       []engine.Step
	dst         *destination
}

// RestoreResult is what a restore did.
type RestoreResult struct {
	From string
	To   string
	Jobs int
	// Steps are the outcomes of the restore's steps, in order.
	Steps   []StepOutcome
	Notices []engine.Notice
	// Bytes is what was loaded, uncompressed.
	Bytes   int64
	Elapsed time.Duration
}

// PrepareRestore plans loading a backup, or part of one, into a database.
// It reads the manifest and checks every file of the backup against it
// before it connects to anything (a backup that does not match is
// ErrCorrupt), then looks at the destination without writing to it: one
// that holds anything is refused unless Force.
func (c *Client) PrepareRestore(ctx context.Context, req RestoreRequest) (*RestoreJob, error) {
	j, err := c.prepareRestore(ctx, req)
	if err != nil {
		return nil, opError("restore", req.To, err)
	}
	return j, nil
}

func (c *Client) prepareRestore(ctx context.Context, req RestoreRequest) (_ *RestoreJob, err error) {
	if req.Dir == "" {
		return nil, fmt.Errorf("%w: no backup to restore", ErrInvalidRequest)
	}
	if err := checkJobs(req.Jobs); err != nil {
		return nil, err
	}
	manifest, identities, err := c.readManifest(ctx, req.Dir)
	if err != nil {
		return nil, err
	}
	if req.To.Kind != manifest.Engine {
		return nil, fmt.Errorf("%w: the backup is of a %s database, and %s is %s",
			engine.ErrUnsupported, manifest.Engine, req.To.Label(), req.To.Kind)
	}
	to, e, err := c.checkWriting(req.To, manifest.Database, req.CreateDatabase)
	if err != nil {
		return nil, err
	}
	units, notices, err := restoreUnits(manifest, req.Selection)
	if err != nil {
		return nil, err
	}
	divided, err := dividedTables(manifest, units, req.Selection)
	if err != nil {
		return nil, err
	}
	if err := req.Guard.checkUnits(manifest, units, divided); err != nil {
		return nil, err
	}
	if err := archive.Verify(ctx, c.rt, req.Dir, manifest); err != nil {
		return nil, err
	}
	var definitions map[int][]byte
	if divided != nil {
		var said []engine.Notice
		if definitions, said, err = c.divide(req.Dir, manifest, identities, units, divided, req.Selection.(Objects), e); err != nil {
			return nil, err
		}
		notices = append(notices, said...)
	}

	shown := *manifest
	shown.Tables, shown.Units = slices.Clone(manifest.Tables), slices.Clone(manifest.Units)
	jobs := jobCount(req.Jobs, e.Caps(), nil)
	j := &RestoreJob{
		From: req.Dir, To: to.Label(), Manifest: &shown, Jobs: jobs, Notices: notices,
		prepared: prepared{sc: &scope.Scope{}}, c: c, req: req, jobs: jobs, manifest: manifest, units: units, identities: identities,
		divided: divided, definitions: definitions, steps: unitSteps(units, e.Caps()),
	}
	j.Steps = slices.Clone(j.steps)
	defer func() {
		if err != nil {
			_ = j.Close()
		}
	}()
	if j.dst, err = c.openDestination(ctx, j.sc, e, to, req.CreateDatabase); err != nil {
		return nil, err
	}
	if err := j.requireRoom(); err != nil {
		return nil, err
	}
	obstacles, err := j.dst.obstacles(ctx, nil, unitSpec(units), req.ContinueOnError)
	if err != nil {
		return nil, err
	}
	j.Notices = append(j.Notices, obstacles...)
	j.Pending = j.dst.pending()
	if manifest.Partial {
		j.Notices = append(j.Notices, engine.Notice{Code: NoticeBackupPartial, Text: partialText(manifest)})
	}
	j.Notices = append(j.Notices, j.dst.olderThan(ctx, manifest)...)
	j.Notices = append(j.Notices, j.dst.notices()...)
	return j, nil
}

// unitSteps are the steps that load units.
func unitSteps(units []archive.Unit, caps engine.Caps) []engine.Step {
	steps := make([]engine.Step, len(units))
	for i, unit := range units {
		steps[i] = engine.Step{
			Phase: unit.Phase, Covers: unit.Covers, Chunk: unit.Chunk,
			Cleanup: unit.Cleanup, Parallel: unit.Parallel && caps.ParallelData, Estimate: unit.Bytes,
		}
	}
	return steps
}

// unitSpec is what is known of what units hold besides tables and rows, for
// engine.LoadChecker. A unit of everything may hold routines.
func unitSpec(units []archive.Unit) engine.Spec {
	var spec engine.Spec
	for _, unit := range units {
		switch unit.Covers.Kind {
		case engine.CoverTriggers:
			spec.Triggers = append(spec.Triggers, engine.Trigger{Table: unit.Covers.Table})
		case engine.CoverRoutines, engine.CoverAll:
			spec.Routines = append(spec.Routines, engine.Routine{})
		}
	}
	return spec
}

// requireRoom refuses a destination the restore would take something from that
// it was not told to replace: anything, unless it is forced.
func (j *RestoreJob) requireRoom() error {
	if !j.req.Force {
		return j.dst.requireEmpty()
	}
	var tables []engine.Object
	for _, unit := range j.units {
		switch unit.Covers.Kind {
		case engine.CoverAll:
			if j.divided == nil {
				return j.dst.requireHeld(j.manifest.Tables)
			}
			for table, in := range j.divided {
				if in {
					tables = append(tables, table)
				}
			}
		case engine.CoverTable:
			tables = append(tables, unit.Covers.Table)
		}
	}
	return j.dst.requireHeld(tables)
}

// requireEmpty refuses a destination that holds anything.
func (d *destination) requireEmpty() error {
	tables := len(d.inventory.Tables)
	others := len(d.inventory.Views) + len(d.inventory.Routines) + len(d.inventory.Events)
	if tables+others == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s already holds %d tables and %d other objects; only a forced restore goes ahead, and it replaces those the backup also holds",
		ErrNotEmpty, d.target.Label(), tables, others)
}

// olderThan gives a notice when the destination's server is of an older
// release series than the one m was taken from.
func (d *destination) olderThan(ctx context.Context, m *archive.Manifest) []engine.Notice {
	session := d.session
	if session == nil {
		session = d.server
	}
	if session == nil {
		return nil
	}
	version, err := session.Version(ctx)
	if err != nil {
		return nil
	}
	here, there := d.engine.Series(version), d.engine.Series(m.ServerVersion)
	if here == nil || there == nil || slices.Compare(here, there) >= 0 {
		return nil
	}
	return []engine.Notice{{Code: NoticeOlderServer, Subject: d.target.Label(), Text: fmt.Sprintf(
		"the backup was taken from a newer server (%s) than %s (%s); it may use what this one lacks",
		m.ServerVersion, d.target.Label(), version)}}
}

// partialText says what a partial backup does not hold.
func partialText(m *archive.Manifest) string {
	text := fmt.Sprintf("the backup is partial: it holds %d tables", len(m.Tables))
	var filtered []string
	for _, table := range m.Tables {
		if _, ok := m.Filters[table.String()]; ok {
			filtered = append(filtered, table.String())
		}
	}
	if len(filtered) > 0 {
		text += ", with only some of the rows of: " + strings.Join(filtered, ", ")
	}
	return text
}

// Run carries out the restore: it checks every file of the backup against
// the manifest again (ErrCorrupt), and that the destination is still one it may
// load into (ErrNotEmpty, unless Force), since either may have changed after preparing,
// then does what is pending, then loads each unit with the
// engine's load. When steps fail it returns the result and an error
// wrapping ErrRestoreFailed and a *Failure.
func (j *RestoreJob) Run(ctx context.Context, onEvent func(engine.Event)) (*RestoreResult, error) {
	if err := j.start("restore", j.To); err != nil {
		return nil, err
	}
	result, err := j.run(ctx, onEvent)
	return result, opError("restore", j.dst.target, err)
}

func (j *RestoreJob) run(ctx context.Context, onEvent func(engine.Event)) (*RestoreResult, error) {
	if err := j.dst.tools.err; err != nil {
		return nil, err
	}
	rt := j.c.rt
	start := rt.Clock().Now()
	if err := archive.Verify(ctx, rt, j.req.Dir, j.manifest); err != nil {
		return nil, err
	}
	if !j.dst.missing {
		// Something may have been put there after preparing, too.
		if err := j.dst.look(ctx); err != nil {
			return nil, err
		}
		if err := j.requireRoom(); err != nil {
			return nil, err
		}
	}
	created, err := j.dst.create(ctx, j.c, j.sc, engine.Database{})
	if err != nil {
		return nil, err
	}
	steps, err := restricted(j.steps, j.dst.loader.Restrict)
	if err != nil {
		return nil, err
	}
	ran, err := j.c.runSteps(ctx, job.Options{
		Steps: steps, Files: j.dst.loader.Files,
		Source: &unitSource{rt: rt, dir: j.req.Dir, manifest: j.manifest, units: j.units, identities: j.identities, definitions: j.definitions, restrict: j.dst.loader.Restrict}, Sink: j.dst.sink(),
		Jobs: j.jobs, ContinueOnError: j.req.ContinueOnError, ReduceError: j.dst.engine.Planner().ReduceError, OnEvent: onEvent,
	}, ErrRestoreFailed)
	return &RestoreResult{
		From: j.From, To: j.To, Jobs: j.jobs, Steps: ran.Steps, Bytes: ran.Bytes,
		Notices: append(slices.Clone(j.Notices), created...), Elapsed: rt.Clock().Now().Sub(start),
	}, err
}

// restricted are steps whose Cleanup, which is the backup's too, goes through
// restrict.
func restricted(steps []engine.Step, restrict engine.Rewrite) ([]engine.Step, error) {
	if restrict == nil {
		return steps, nil
	}
	out := slices.Clone(steps)
	for i := range out {
		if out[i].Cleanup == "" {
			continue
		}
		var sql strings.Builder
		if err := restrict(strings.NewReader(out[i].Cleanup), &sql); err != nil {
			return nil, err
		}
		out[i].Cleanup = sql.String()
	}
	return out, nil
}

// unitSource is where a restore's steps come from: each step's stream is
// the content of one unit of the backup, by the step's index.
type unitSource struct {
	rt       *toolkit.Runtime
	dir      string
	manifest *archive.Manifest
	units    []archive.Unit
	// identities open the units of an encrypted backup.
	identities []age.Identity
	// definitions are in place of the content of some units.
	definitions map[int][]byte
	// restrict keeps the load from obeying what is not SQL (engine.Loader).
	restrict engine.Rewrite
}

// Input opens the step's unit.
func (s *unitSource) Input(_ context.Context, u job.Unit) (job.Input, error) {
	if sql, ok := s.definitions[u.Index]; ok {
		return job.Input{Reader: bytes.NewReader(sql), Rewrite: s.restrict}, nil
	}
	reader, err := archive.OpenUnit(s.rt, s.dir, s.manifest, s.units[u.Index], s.identities...)
	if err != nil {
		return job.Input{}, err
	}
	return job.Input{Reader: reader, Rewrite: s.restrict, Done: func(error) error { return reader.Close() }}, nil
}

package siphon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/job"
	"github.com/jlrickert/siphon/internal/scope"
)

// BackupRequest describes a backup.
type BackupRequest struct {
	// From is the database backed up.
	From engine.Target
	// Dir is the directory to make for the backup. It must not exist.
	Dir string
	// Selection and Rows narrow what is backed up. Nil is the whole
	// database. A backup that does not hold the whole database is marked
	// partial, with its row filters.
	Selection Selection
	Rows      Rows
	// Read is how the source is read: engine.PerTable (the default) or
	// engine.Snapshot, one consistent read that can only be restored whole.
	Read engine.Read
	// KeepDefiner keeps the definers of views, routines, triggers and
	// events (Caps.Definers). Without it they are stripped as the backup is
	// taken, so a restore makes them as whoever restores.
	KeepDefiner bool
	// Compression of the backup's files. Empty is zstd.
	Compression archive.Compression
	// Jobs is how many steps read at once. Zero chooses.
	Jobs int
	// Guard, when set, may refuse what the selection came to.
	Guard Guard
}

// BackupJob is a prepared backup: what it will do, and nothing done yet.
// Preparing connected to the source only to read it, and made nothing:
// the directory is made by Run. Close lets go of its connections, whether
// or not it ran. Not running it is a dry run.
type BackupJob struct {
	From string `json:"from"`
	// Dir is the directory Run makes for the backup.
	Dir string `json:"dir"`
	// Steps are the plan, in the order its steps run; each becomes one file
	// of the backup.
	Steps   []engine.Step   `json:"steps"`
	Notices []engine.Notice `json:"notices,omitempty"`
	// Jobs is how many steps will run at once.
	Jobs int `json:"jobs"`

	c           *Client
	sc          *scope.Scope
	ownsScope   bool
	src         *source
	compression archive.Compression
	version     string

	mu   sync.Mutex
	used bool
}

// BackupResult is what a backup did.
type BackupResult struct {
	From string `json:"from"`
	Dir  string `json:"dir"`
	Jobs int    `json:"jobs"`
	// Steps are the outcomes of the plan's steps, in plan order.
	Steps   []StepOutcome   `json:"steps"`
	Notices []engine.Notice `json:"notices,omitempty"`
	// Bytes is what was read, uncompressed.
	Bytes   int64         `json:"bytes"`
	Elapsed time.Duration `json:"elapsed"`
	// Manifest describes the finished backup; nil when it failed.
	Manifest *archive.Manifest `json:"manifest,omitempty"`
}

// PrepareBackup plans a backup of a database, or part of one, into a new
// directory: one compressed file per step of the plan, and a manifest with
// the checksum of each, written last. It connects to read only, and makes
// nothing. A request the engine cannot honour, or a directory that is there
// already, is refused before anything connects.
func (c *Client) PrepareBackup(ctx context.Context, req BackupRequest) (*BackupJob, error) {
	j, err := c.prepareBackup(ctx, req)
	if err != nil {
		return nil, opError("backup", req.From, err)
	}
	return j, nil
}

func (c *Client) prepareBackup(ctx context.Context, req BackupRequest) (_ *BackupJob, err error) {
	from, e, compression, err := c.checkBackup(req)
	if err != nil {
		return nil, err
	}
	sc := scope.New(c.rt)
	defer func() {
		if err != nil {
			_ = sc.Close()
		}
	}()
	need := engine.Need{
		Database: from.Database, Tools: true, ToolSocket: e.ToolSocket(from.Address.Port),
		Purpose: "back up " + databaseName(from) + " from " + from.Label(),
	}
	src, err := c.openSource(ctx, sc, e, from, need, req.Selection, req.Rows, engine.ContentAll, req.Read, req.KeepDefiner)
	if err != nil {
		return nil, err
	}
	if err := req.Guard.checkSource(src); err != nil {
		return nil, err
	}
	j, err := c.newBackupJob(ctx, sc, src, req, compression)
	if err != nil {
		return nil, err
	}
	j.ownsScope = true
	return j, nil
}

// checkBackup refuses a backup that cannot be taken, before anything
// connects, and settles its source: the engine's default port.
func (c *Client) checkBackup(req BackupRequest) (engine.Target, engine.Engine, archive.Compression, error) {
	if req.Dir == "" {
		return req.From, nil, "", fmt.Errorf("%w: a backup needs a directory to write to", ErrInvalidRequest)
	}
	compression, err := archive.ParseCompression(string(req.Compression))
	if err != nil {
		return req.From, nil, "", fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if req.Jobs < 0 {
		return req.From, nil, "", fmt.Errorf("%w: jobs must not be negative", ErrInvalidRequest)
	}
	from, e, err := c.prepareTarget(req.From)
	if err != nil {
		return from, nil, "", err
	}
	caps := e.Caps()
	if err := requireDatabase(from, caps); err != nil {
		return from, nil, "", err
	}
	if err := checkRead(req.Read, caps, from, req.Rows); err != nil {
		return from, nil, "", err
	}
	if req.KeepDefiner && !caps.Definers {
		return from, nil, "", fmt.Errorf("%w: %s objects have no definers to keep", engine.ErrUnsupported, from.Kind)
	}
	if err := checkSelection(req.Selection, engine.ContentAll, req.Rows); err != nil {
		return from, nil, "", err
	}
	if err := c.requireNoDir(req.Dir); err != nil {
		return from, nil, "", err
	}
	if err := c.requireFile(from, caps); err != nil {
		return from, nil, "", err
	}
	return from, e, compression, nil
}

// newBackupJob plans the backup of src, open in sc, into req.Dir.
func (c *Client) newBackupJob(ctx context.Context, sc *scope.Scope, src *source, req BackupRequest, compression archive.Compression) (*BackupJob, error) {
	if err := c.planSource(ctx, src); err != nil {
		return nil, err
	}
	version, err := src.session.Version(ctx)
	if err != nil {
		return nil, err
	}
	caps := src.engine.Caps()
	jobs := 1
	if _, snapshot := src.spec.Read.(engine.Snapshot); !snapshot && caps.ParallelData {
		jobs = job.Jobs(req.Jobs)
	}
	j := &BackupJob{
		From: src.target.Label(), Dir: req.Dir, Steps: src.plan.Steps, Jobs: jobs,
		c: c, sc: sc, src: src, compression: compression, version: version,
	}
	j.Notices = append(append(j.Notices, src.notices...), src.planNotices...)
	return j, nil
}

// Run takes the backup: it makes the directory, writes a file per step and
// the manifest last. When anything fails the directory is removed, and the
// error wraps ErrBackupFailed (and a *Failure when steps failed).
func (j *BackupJob) Run(ctx context.Context, onEvent func(engine.Event)) (*BackupResult, error) {
	j.mu.Lock()
	if j.used {
		j.mu.Unlock()
		return nil, &OpError{Op: "backup", Target: j.From, Err: ErrJobUsed}
	}
	j.used = true
	j.mu.Unlock()

	result, err := j.run(ctx, onEvent)
	return result, opError("backup", j.src.target, err)
}

func (j *BackupJob) run(ctx context.Context, onEvent func(engine.Event)) (*BackupResult, error) {
	rt := j.c.rt
	start := rt.Clock().Now()
	if j.src.toolErr != nil {
		return nil, fmt.Errorf("%w: %w", ErrBackupFailed, j.src.toolErr)
	}
	if err := archive.Create(rt, j.Dir); err != nil {
		if errors.Is(err, archive.ErrExists) {
			err = fmt.Errorf("%w: %w", ErrBackupExists, err)
		}
		return nil, fmt.Errorf("%w: %w", ErrBackupFailed, err)
	}
	result := &BackupResult{From: j.From, Dir: j.Dir, Jobs: j.Jobs, Notices: append([]engine.Notice(nil), j.Notices...)}
	plan := j.src.plan
	sink := &unitSink{rt: rt, dir: j.Dir, compression: j.compression, units: make([]archive.Unit, len(plan.Steps))}
	run, err := job.Run(ctx, rt, job.Options{
		Steps: plan.Steps, Files: plan.Files,
		Source:      job.Dumps{Paths: j.src.dumps, Rewrite: j.src.engine.Planner().Rewrite},
		Sink:        sink,
		Jobs:        j.Jobs,
		ReduceError: j.src.engine.Planner().ReduceError,
		OnEvent:     onEvent,
	})
	if run != nil {
		result.Steps, result.Bytes = run.Steps, run.Bytes
		if err == nil {
			err = run.Err()
		}
	}
	if err == nil {
		manifest := j.manifest(sink.units, start)
		if err = archive.WriteManifest(rt, j.Dir, manifest); err == nil {
			result.Manifest = manifest
		}
	}
	result.Elapsed = rt.Clock().Now().Sub(start)
	if err != nil {
		// A backup without its manifest is not one; leave nothing behind.
		_ = rt.Remove(j.Dir, true)
		return result, fmt.Errorf("%w: %w", ErrBackupFailed, err)
	}
	return result, nil
}

// manifest describes the backup whose files are units.
func (j *BackupJob) manifest(units []archive.Unit, start time.Time) *archive.Manifest {
	src, spec, inventory := j.src, j.src.spec, j.src.inventory
	_, snapshot := spec.Read.(engine.Snapshot)
	m := &archive.Manifest{
		Format: archive.FormatVersion, Name: filepath.Base(j.Dir), CreatedAt: start.UTC(),
		Engine: src.target.Kind, ServerVersion: j.version,
		Source: src.target.Label(), Database: databaseName(src.target),
		Compression: j.compression, Snapshot: snapshot, KeepDefiner: spec.KeepDefiner,
		Tables: make([]engine.Object, 0, len(spec.Tables)),
		Units:  units,
	}
	m.Partial = len(spec.Tables) < len(inventory.Tables) ||
		len(spec.Views) < len(inventory.Views) ||
		len(spec.Routines) < len(inventory.Routines) ||
		len(spec.Events) < len(inventory.Events) ||
		len(spec.Triggers) < len(inventory.Triggers)
	parents := func(table engine.Table) {
		if len(table.Parents) == 0 {
			return
		}
		if m.Parents == nil {
			m.Parents = map[string][]engine.Object{}
		}
		m.Parents[table.String()] = table.Parents
	}
	for _, table := range triggerTables(src) {
		parents(table)
	}
	for _, work := range spec.Tables {
		m.Tables = append(m.Tables, work.Table.Object)
		parents(work.Table)
		if work.Filter.IsZero() {
			continue
		}
		m.Partial = true
		if m.Filters == nil {
			m.Filters = map[string]archive.Filter{}
		}
		m.Filters[work.Table.String()] = archive.FilterOf(work.Filter)
	}
	slices.SortFunc(m.Tables, func(a, b engine.Object) int { return strings.Compare(a.String(), b.String()) })
	return m
}

// Close lets go of everything the job holds open. A job that is closed
// cannot run.
func (j *BackupJob) Close() error {
	j.mu.Lock()
	j.used = true
	j.mu.Unlock()
	if !j.ownsScope {
		return nil
	}
	return j.sc.Close()
}

// RecoveryPlan describes the backup a transfer takes first of what its
// destination would lose (Job.Recovery), for a dry run to show. It cannot
// be run on its own: the transfer runs it, and its connections are the
// transfer's.
type RecoveryPlan struct {
	// Dir is the directory the backup is made in.
	Dir string `json:"dir"`
	// Steps are its plan, in the order they run; each becomes one file of
	// the backup.
	Steps   []engine.Step   `json:"steps"`
	Notices []engine.Notice `json:"notices,omitempty"`
	// Jobs is how many steps will run at once.
	Jobs int `json:"jobs"`
}

// plan describes j for a dry run, in copies a caller cannot change j by.
func (j *BackupJob) plan() *RecoveryPlan {
	return &RecoveryPlan{Dir: j.Dir, Steps: slices.Clone(j.Steps), Notices: slices.Clone(j.Notices), Jobs: j.Jobs}
}

// prepareRecovery plans the backup a transfer takes first of what its
// destination would lose: the tables and views of the destination the
// transfer replaces, with their triggers, and its routines or events when
// those are replaced. It returns nil when the destination holds none of
// them. The backup reads the destination over the link the transfer opened
// to it, so nothing is asked for again. Definers are stripped, as in any
// backup that does not ask to keep them, so whoever restores it can.
func (c *Client) prepareRecovery(ctx context.Context, j *Job, spec engine.Spec) (*BackupJob, error) {
	dst := j.dst
	existing := map[string]bool{}
	for _, table := range dst.inventory.Tables {
		existing[table.String()] = true
	}
	for _, view := range dst.inventory.Views {
		existing[view.String()] = true
	}
	sel := exactly{tables: map[string]bool{}, views: map[string]bool{}}
	for _, work := range spec.Tables {
		if name := work.Table.String(); existing[name] {
			sel.tables[name] = true
		}
	}
	for _, view := range spec.Views {
		if name := view.String(); existing[name] {
			sel.views[name] = true
		}
	}
	sel.routines = (len(spec.Routines) > 0 || spec.Others) && len(dst.inventory.Routines) > 0
	sel.events = len(spec.Events) > 0 && len(dst.inventory.Events) > 0
	if sel.empty() {
		return nil, nil
	}
	src, err := newSource(j.engine, dst.target, dst.session, dst.link, dst.inventory, sel, Rows{}, engine.ContentAll, nil, false)
	if err != nil {
		return nil, err
	}
	return c.newBackupJob(ctx, j.sc, src, BackupRequest{Dir: j.req.RecoveryDir, Jobs: j.req.Jobs}, archive.Zstd)
}

// exactly is a selection of objects by their names (Object.String), made
// inside the library for a recovery backup. No caller can give one.
type exactly struct {
	tables, views    map[string]bool
	routines, events bool
}

func (exactly) selection() {}

func (e exactly) empty() bool {
	return len(e.tables) == 0 && len(e.views) == 0 && !e.routines && !e.events
}

// resolveExactly fills spec with what e names of inv.
func resolveExactly(spec *engine.Spec, inv *engine.Inventory, e exactly, caps engine.Caps) {
	selected := map[string]bool{}
	for _, table := range inv.Tables {
		if e.tables[table.String()] {
			spec.Tables = append(spec.Tables, engine.TableWork{Table: table})
			selected[table.String()] = true
		}
	}
	for _, view := range inv.Views {
		if e.views[view.String()] {
			spec.Views = append(spec.Views, view)
		}
	}
	for _, trigger := range inv.Triggers {
		if selected[trigger.Table] {
			spec.Triggers = append(spec.Triggers, trigger)
		}
	}
	if e.routines {
		spec.Routines, spec.Others = inv.Routines, caps.Others
	}
	if e.events {
		spec.Events = inv.Events
	}
}

// VerifyBackup checks the backup in dir against its manifest and returns
// the manifest. The error wraps ErrCorrupt when a file is missing or does
// not match, and ErrNotBackup when dir holds no finished backup.
func (c *Client) VerifyBackup(ctx context.Context, dir string) (*archive.Manifest, error) {
	manifest, err := archive.ReadManifest(c.rt, dir)
	if err == nil {
		err = archive.Verify(ctx, c.rt, dir, manifest)
	}
	if err != nil {
		return manifest, &OpError{Op: "verify", Target: dir, Err: err}
	}
	return manifest, nil
}

// ListBackups returns the finished backups directly inside root, newest
// first. A directory that does not exist holds none.
func (c *Client) ListBackups(_ context.Context, root string) ([]archive.Entry, error) {
	entries, err := archive.List(c.rt, root)
	if err != nil {
		return nil, &OpError{Op: "list", Target: root, Err: err}
	}
	return entries, nil
}

// ExtractBackup writes the SQL of the backup in dir to w, decompressed, in
// the order a restore loads it, and returns how many bytes it wrote. The
// backup is verified first, so nothing is written from one that is
// corrupt.
func (c *Client) ExtractBackup(ctx context.Context, dir string, w io.Writer) (int64, error) {
	manifest, err := c.VerifyBackup(ctx, dir)
	if err != nil {
		return 0, err
	}
	n, err := archive.Extract(ctx, c.rt, dir, manifest, w)
	if err != nil {
		return n, &OpError{Op: "extract", Target: dir, Err: err}
	}
	return n, nil
}

package siphon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"time"

	"filippo.io/age"
	"github.com/jlrickert/cli-toolkit/toolkit"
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
	// EncryptFor are the public keys the backup is encrypted for. The private
	// key of any one of them opens it. Without them it is not encrypted.
	EncryptFor []age.Recipient
	// Jobs is how many steps read at once. Zero chooses.
	Jobs int
	// Guard, when set, may refuse what the selection came to.
	Guard Guard
	// SkipBroken leaves out the views that no longer work, because something
	// they use or their owner is gone, and names them in a notice (NoticeBrokenViews). Without
	// it such a view fails the backup where the dump tool cannot read it. A
	// transfer's recovery backup always leaves them out: what is about to be
	// replaced may well be what is broken.
	SkipBroken bool
}

// NoticeBrokenViews is the code of the notice that names the views
// SkipBroken left out.
const NoticeBrokenViews = "broken-views"

func (r BackupRequest) reading() reading {
	return reading{selection: r.Selection, rows: r.Rows, content: engine.ContentAll, read: r.Read, keepDefiner: r.KeepDefiner, guard: r.Guard, skipBroken: r.SkipBroken}
}

// BackupJob is a prepared backup: what it will do, and nothing done yet.
// Preparing connected to the source only to read it, and made nothing:
// the directory is made by Run. Close lets go of its connections, whether
// or not it ran. Not running it is a dry run.
type BackupJob struct {
	From string
	// Dir is the directory Run makes for the backup.
	Dir string
	// Steps are the plan, in the order its steps run; each becomes one file
	// of the backup.
	Steps   []engine.Step
	Notices []engine.Notice
	// Jobs is how many steps will run at once.
	Jobs int

	prepared
	c           *Client
	jobs        int
	src         *source
	compression archive.Compression
	recipients  []age.Recipient
}

// BackupResult is what a backup did.
type BackupResult struct {
	From string
	Dir  string
	Jobs int
	// Steps are the outcomes of the plan's steps, in plan order.
	Steps   []StepOutcome
	Notices []engine.Notice
	// Bytes is what was read, uncompressed.
	Bytes   int64
	Elapsed time.Duration
	// Manifest describes the finished backup; nil when it failed.
	Manifest *archive.Manifest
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
	e, err := c.checkBackup(&req)
	if err != nil {
		return nil, err
	}
	sc := &scope.Scope{}
	defer func() {
		if err != nil {
			_ = sc.Close()
		}
	}()
	src, err := c.openSource(ctx, sc, e, req.From, req.reading())
	if err != nil {
		return nil, err
	}
	return c.newBackupJob(ctx, sc, src, req)
}

// checkBackup refuses a backup that cannot be taken, before anything
// connects, and settles its source and its compression.
func (c *Client) checkBackup(req *BackupRequest) (engine.Engine, error) {
	if req.Dir == "" {
		return nil, fmt.Errorf("%w: a backup needs a directory to write to", ErrInvalidRequest)
	}
	var err error
	if req.Compression, err = archive.ParseCompression(string(req.Compression)); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if err := checkRecipients(req.EncryptFor); err != nil {
		return nil, err
	}
	if err := checkJobs(req.Jobs); err != nil {
		return nil, err
	}
	from, e, err := c.checkReading(req.From, req.reading())
	if err != nil {
		return nil, err
	}
	req.From = from
	if err := c.requireNoDir(req.Dir); err != nil {
		return nil, err
	}
	return e, c.requireFile(from, e.Caps())
}

// newBackupJob plans the backup of src into req.Dir. Closing the job closes
// sc.
func (c *Client) newBackupJob(ctx context.Context, sc *scope.Scope, src *source, req BackupRequest) (*BackupJob, error) {
	if err := c.planSource(ctx, src); err != nil {
		return nil, err
	}
	jobs := jobCount(req.Jobs, src.engine.Caps(), src.spec.Read)
	return &BackupJob{
		From: src.target.Label(), Dir: req.Dir,
		Steps: cloneSteps(src.plan.Steps), Notices: slices.Clone(src.notices), Jobs: jobs,
		prepared: prepared{sc: sc}, c: c, jobs: jobs, src: src, compression: req.Compression, recipients: slices.Clone(req.EncryptFor),
	}, nil
}

// Run takes the backup: it makes the directory, writes a file per step and
// the manifest last. When anything fails the directory is removed, and the
// error wraps ErrBackupFailed (and a *Failure when steps failed).
func (j *BackupJob) Run(ctx context.Context, onEvent func(engine.Event)) (*BackupResult, error) {
	if err := j.start("backup", j.From); err != nil {
		return nil, err
	}
	result, err := j.run(ctx, onEvent)
	if err != nil && !errors.Is(err, ErrBackupFailed) {
		err = fmt.Errorf("%w: %w", ErrBackupFailed, err)
	}
	return result, opError("backup", j.src.target, err)
}

func (j *BackupJob) run(ctx context.Context, onEvent func(engine.Event)) (*BackupResult, error) {
	if err := j.src.tools.err; err != nil {
		return nil, err
	}
	rt := j.c.rt
	start := rt.Clock().Now()
	if err := archive.Create(rt, j.Dir); errors.Is(err, archive.ErrExists) {
		return nil, fmt.Errorf("%w: %w", ErrBackupExists, err)
	} else if err != nil {
		return nil, err
	}
	plan := j.src.plan
	sink := &unitSink{rt: rt, dir: j.Dir, compression: j.compression, recipients: j.recipients, units: make([]archive.Unit, len(plan.Steps))}
	ran, err := j.c.runSteps(ctx, job.Options{
		Steps: plan.Steps, Files: plan.Files, Source: job.Dumps{Paths: j.src.tools.paths}, Sink: sink,
		Jobs: j.jobs, AnyOrder: true, ReduceError: j.src.engine.Planner().ReduceError, OnEvent: onEvent,
	}, ErrBackupFailed)
	result := &BackupResult{
		From: j.From, Dir: j.Dir, Jobs: j.jobs, Notices: slices.Clone(j.Notices), Steps: ran.Steps, Bytes: ran.Bytes,
	}
	if err == nil {
		manifest := j.manifest(sink.units, start)
		if err = archive.WriteManifest(rt, j.Dir, manifest, j.recipients...); err == nil {
			result.Manifest = manifest
		}
	}
	if err != nil {
		// A backup without its manifest is not one; leave nothing behind.
		_ = rt.Remove(j.Dir, true)
	}
	result.Elapsed = rt.Clock().Now().Sub(start)
	return result, err
}

// manifest describes the backup whose files are units.
func (j *BackupJob) manifest(units []archive.Unit, start time.Time) *archive.Manifest {
	src, spec, inventory := j.src, j.src.spec, j.src.inventory
	_, snapshot := spec.Read.(engine.Snapshot)
	m := &archive.Manifest{
		Format: archive.FormatVersion, Name: filepath.Base(j.Dir), CreatedAt: start.UTC(),
		Engine: src.target.Kind, ServerVersion: src.version,
		Source: src.target.Label(), Database: databaseName(src.target),
		Compression: j.compression, Encrypted: len(j.recipients) > 0, Snapshot: snapshot, KeepDefiner: spec.KeepDefiner,
		Tables: make([]engine.Object, 0, len(spec.Tables)),
		Units:  units,
	}
	m.Partial = len(spec.Tables) < len(inventory.Tables) ||
		len(spec.Views) < len(inventory.Views) ||
		len(spec.Routines) < len(inventory.Routines) ||
		len(spec.Events) < len(inventory.Events) ||
		len(spec.Triggers) < len(inventory.Triggers) ||
		(src.engine.Caps().Others && !spec.Others)
	parents := func(table engine.Table) {
		if len(table.Parents) == 0 {
			return
		}
		if m.Parents == nil {
			m.Parents = map[string][]engine.Object{}
		}
		m.Parents[table.String()] = table.Parents
	}
	for _, table := range src.triggerTables() {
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
	slices.SortFunc(m.Tables, compareObjects)
	return m
}

// unitSink is where a backup's steps go: each step's stream into a file of
// its own in the backup. It keeps each file's manifest entry by the step's
// index, so steps that finish together do not contend.
type unitSink struct {
	rt          *toolkit.Runtime
	dir         string
	compression archive.Compression
	recipients  []age.Recipient
	units       []archive.Unit
}

// Output makes the step's file.
func (s *unitSink) Output(_ context.Context, u job.Unit) (job.Output, error) {
	w, err := archive.CreateUnit(s.rt, s.dir, u.Index, archive.Unit{
		Phase: u.Step.Phase, Covers: u.Step.Covers, Chunk: u.Step.Chunk,
		Parallel: u.Step.Parallel, Cleanup: u.Step.Cleanup,
	}, s.compression, s.recipients...)
	if err != nil {
		return job.Output{}, err
	}
	return job.Output{Writer: w, Done: func(error) error {
		err := w.Close()
		s.units[u.Index] = w.Entry()
		return err
	}}, nil
}

// readManifest reads the manifest of the backup in dir, and gives the keys
// that open the rest of it when it is encrypted.
func (c *Client) readManifest(ctx context.Context, dir string) (*archive.Manifest, []age.Identity, error) {
	encrypted, err := archive.IsEncrypted(c.rt, dir)
	if err != nil {
		return nil, nil, err
	}
	var identities []age.Identity
	if encrypted {
		if identities, err = c.identities(ctx); err != nil {
			return nil, nil, fmt.Errorf("%s is encrypted: %w", dir, err)
		}
	}
	manifest, err := archive.ReadManifest(c.rt, dir, identities...)
	return manifest, identities, err
}

// VerifyBackup checks the backup in dir against its manifest and returns
// the manifest. The error wraps ErrCorrupt when a file is missing or does
// not match, and ErrNotBackup when dir holds no finished backup.
func (c *Client) VerifyBackup(ctx context.Context, dir string) (*archive.Manifest, error) {
	manifest, _, err := c.verifyBackup(ctx, dir)
	return manifest, err
}

func (c *Client) verifyBackup(ctx context.Context, dir string) (*archive.Manifest, []age.Identity, error) {
	manifest, identities, err := c.readManifest(ctx, dir)
	if err == nil {
		err = archive.Verify(ctx, c.rt, dir, manifest)
	}
	if err != nil {
		return manifest, nil, &OpError{Op: "verify", Target: dir, Err: err}
	}
	return manifest, identities, nil
}

// ListBackups returns the finished backups directly inside root, newest
// first, and then those that cannot be read, with why (archive.Entry). A
// directory that does not exist holds none. Keys that cannot be had leave the
// encrypted ones unread, and are no error of the list's.
func (c *Client) ListBackups(ctx context.Context, root string) ([]archive.Entry, error) {
	var failed error
	entries, err := archive.List(c.rt, root, func() (ids []age.Identity) {
		ids, failed = c.identities(ctx)
		return ids
	})
	if err != nil {
		return nil, &OpError{Op: "list", Target: root, Err: err}
	}
	for i := range entries {
		if failed != nil && errors.Is(entries[i].Err, ErrNeedsKey) {
			entries[i].Err = fmt.Errorf("%w: %w", ErrNeedsKey, failed)
		}
	}
	return entries, nil
}

// ExtractBackup writes the SQL of the backup in dir to w, decrypted and
// decompressed, in the order a restore loads it, and returns how many bytes it
// wrote. The backup is verified first, so nothing is written from one that is
// corrupt.
func (c *Client) ExtractBackup(ctx context.Context, dir string, w io.Writer) (int64, error) {
	manifest, identities, err := c.verifyBackup(ctx, dir)
	if err != nil {
		return 0, err
	}
	n, err := archive.Extract(ctx, c.rt, dir, manifest, w, identities...)
	if err != nil {
		return n, &OpError{Op: "extract", Target: dir, Err: err}
	}
	return n, nil
}

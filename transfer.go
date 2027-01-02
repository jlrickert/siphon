package siphon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"filippo.io/age"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/job"
	"github.com/jlrickert/siphon/internal/scope"
)

// Destination is where a transfer writes: [ToDatabase] or [ToFile].
type Destination interface{ destination() }

// ToDatabase writes into a database of the source's engine.
type ToDatabase struct {
	// Target is the destination. On a server, a target without a database
	// takes the source's database name.
	Target engine.Target
	// CreateDatabase makes the database when it does not exist on its
	// server, like the source's where the engine can. Without it a missing
	// database is ErrNoSuchDatabase. (A database that is a file is made
	// whether or not it is set.)
	CreateDatabase bool
}

func (ToDatabase) destination() {}

// ToFile writes the dump into a file, as the engine's load would read it.
// A name ending in .gz or .zst is compressed. A file there already is
// replaced.
type ToFile struct {
	Path string
}

func (ToFile) destination() {}

// TransferRequest describes a transfer.
type TransferRequest struct {
	// From is the database read.
	From engine.Target
	// To is where it goes.
	To Destination
	// Content is what moves: definitions and rows, or one of them.
	Content engine.Content
	// Read is how the source is read: engine.PerTable (the default) or
	// engine.Snapshot.
	Read engine.Read
	// Selection and Rows narrow what moves. Nil is the whole database.
	Selection Selection
	Rows      Rows
	// KeepDefiner keeps the definers of views, routines, triggers and
	// events (Caps.Definers). Without it they are created as whoever loads
	// them.
	KeepDefiner bool
	// Jobs is how many steps run at once. Zero chooses.
	Jobs int
	// ContinueOnError carries on with the steps that can still succeed
	// after one fails.
	ContinueOnError bool
	// RecoveryDir, when set, is a directory to make and back up into,
	// before anything is written, what the destination holds that the
	// transfer replaces: the tables and views of the same names, with their
	// triggers and partitions, triggers of the same names, and its routines
	// or events when those are replaced. Run refuses with
	// ErrDestinationChanged when it would replace something else by then. The
	// directory must not exist. No backup is taken, and the directory is not
	// looked at, when there is nothing to lose: the destination holds none
	// of them, it is missing, it is a dump file, or rows are only appended.
	RecoveryDir string
	// OnRecovery, when set, is given that backup once it is finished and
	// before anything is written to the destination, for a caller that keeps
	// its own record of backups. An error stops the transfer there.
	OnRecovery func(*BackupResult) error
	// EncryptFor are the public keys that backup is encrypted for, as
	// BackupRequest.EncryptFor. What moves is not encrypted.
	EncryptFor []age.Recipient
	// Guard, when set, may refuse what the selection came to.
	Guard Guard
	// SkipBroken is as BackupRequest.SkipBroken.
	SkipBroken bool
}

func (r TransferRequest) reading() reading {
	return reading{selection: r.Selection, rows: r.Rows, content: r.Content, read: r.Read, keepDefiner: r.KeepDefiner, guard: r.Guard, skipBroken: r.SkipBroken}
}

// recovers reports whether r may take a recovery backup: it names a
// directory for one, writes into a database, and replaces what is there.
func (r TransferRequest) recovers() bool {
	_, toDatabase := r.To.(ToDatabase)
	return r.RecoveryDir != "" && toDatabase && r.Content != engine.ContentDataAppend
}

// Action is something a job does besides moving data, which a dry run
// reports instead.
type Action struct {
	Kind    string
	Subject string
	Text    string
}

// The kinds of Action, and codes of notices a transfer gives.
const (
	ActionCreateDatabase = "create-database"
	// ActionRecoveryBackup: what the destination would lose is backed up
	// first (TransferRequest.RecoveryDir).
	ActionRecoveryBackup  = "recovery-backup"
	NoticeCreatedDatabase = "created-database"
	NoticeToolMissing     = "tool-missing"
)

// Job is a prepared transfer: what it will do, and nothing done yet.
// Preparing connected to the source and the destination only to read.
// Run carries it out; Close lets go of its connections, whether or not it
// ran. Not running it is a dry run.
type Job struct {
	From string
	To   string
	// Steps are the plan, in the order its steps run.
	Steps []engine.Step
	// Notices are what a person should know before it runs.
	Notices []engine.Notice
	// Pending are what Run does before moving anything.
	Pending []Action
	// Jobs is how many steps will run at once.
	Jobs int
	// Recovery describes the backup Run takes first of what the destination
	// would lose (TransferRequest.RecoveryDir); nil when none is taken. It is
	// only a description: the backup is the transfer's to run.
	Recovery *RecoveryPlan

	prepared
	c     *Client
	req   TransferRequest
	src   *source
	files map[string]string
	jobs  int
	// recovery is run first, and lost what it was planned for.
	recovery *BackupJob
	lost     exactly
	// dst is the database written to, like what it is made like when it is
	// missing, and file the file written to instead.
	dst  *destination
	like engine.Database
	file string
}

// TransferResult is what a transfer did.
type TransferResult struct {
	From string
	To   string
	Jobs int
	// Steps are the outcomes of the plan's steps, in plan order.
	Steps []StepOutcome
	// Notices are the job's, and what running it added.
	Notices []engine.Notice
	// Bytes is what moved, uncompressed.
	Bytes   int64
	Elapsed time.Duration
	// Recovery is the backup taken first of what the destination lost, also
	// when the transfer then failed; nil when none was taken.
	Recovery *BackupResult
}

// PrepareTransfer plans a transfer of a database, or part of one, into
// another of the same engine or into a file. It connects to read only:
// what the source holds, whether the destination exists and what it holds.
// It writes nothing. A request the engine cannot honour is refused before
// anything connects.
func (c *Client) PrepareTransfer(ctx context.Context, req TransferRequest) (*Job, error) {
	j, err := c.prepareTransfer(ctx, req)
	if err != nil {
		return nil, opError("transfer", req.From, err)
	}
	return j, nil
}

func (c *Client) prepareTransfer(ctx context.Context, req TransferRequest) (_ *Job, err error) {
	e, err := c.checkTransfer(&req)
	if err != nil {
		return nil, err
	}
	if err := c.requireFile(req.From, e.Caps()); err != nil {
		return nil, err
	}
	j := &Job{From: req.From.Label(), prepared: prepared{sc: &scope.Scope{}}, c: c, req: req}
	defer func() {
		if err != nil {
			_ = j.Close()
		}
	}()
	if j.src, err = c.openSource(ctx, j.sc, e, req.From, req.reading()); err != nil {
		return nil, err
	}
	// The destination is looked at before the source is planned: finding out
	// that it cannot take the move costs less.
	switch to := req.To.(type) {
	case ToDatabase:
		j.To = to.Target.Label()
		if err := j.prepareDatabase(ctx, to); err != nil {
			return nil, err
		}
	case ToFile:
		j.To, j.file = to.Path, to.Path
	}
	if err := c.planSource(ctx, j.src); err != nil {
		return nil, err
	}
	if j.dst != nil {
		obstacles, err := j.dst.obstacles(ctx, j.src.session, j.src.spec, req.ContinueOnError)
		if err != nil {
			return nil, err
		}
		j.src.notices = append(j.src.notices, obstacles...)
	}
	j.Steps, j.Notices, j.files = cloneSteps(j.src.plan.Steps), j.src.notices, j.src.plan.Files
	if j.jobs = jobCount(req.Jobs, e.Caps(), req.Read); j.dst == nil {
		// One file is written in order.
		j.jobs = 1
	}
	if j.Jobs = j.jobs; j.dst == nil {
		return j, nil
	}

	j.Notices = addNotices(j.Notices, j.dst.notices()...)
	if j.files, err = mergeFiles(j.src.plan.Files, j.dst.loader.Files); err != nil {
		return nil, err
	}
	if req.recovers() && !j.dst.missing {
		if err := j.prepareRecovery(ctx); err != nil {
			return nil, fmt.Errorf("planning the backup of what %s would lose: %w", j.To, err)
		}
	}
	return j, nil
}

// prepareDatabase looks at the database the transfer writes to.
func (j *Job) prepareDatabase(ctx context.Context, to ToDatabase) (err error) {
	src := j.src
	if j.dst, err = j.c.openDestination(ctx, j.sc, src.engine, to.Target, to.CreateDatabase); err != nil {
		return err
	}
	if j.dst.session != nil {
		// Two addresses can lead to one server.
		if same, err := src.session.SameDatabase(ctx, j.dst.session); err != nil {
			return err
		} else if same {
			return fmt.Errorf("%w: %s and %s lead to it", ErrSameDatabase, j.From, j.To)
		}
	}
	j.Pending = j.dst.pending()
	if j.dst.missing && src.engine.Caps().Servers {
		j.like = describeDatabase(ctx, src.session, src.target.Database)
	}
	if !j.req.Content.Structure() {
		if err := j.dst.requireTables(src.spec); err != nil {
			return err
		}
	}
	if j.req.Content == engine.ContentDataAppend {
		return nil
	}
	return j.dst.requireWhole(src.spec, src.inventory)
}

// checkTransfer refuses a request that cannot be carried out, before
// anything connects, and settles its targets: their engine's default port,
// and the destination's database when it names none.
func (c *Client) checkTransfer(req *TransferRequest) (engine.Engine, error) {
	switch req.Content {
	case engine.ContentAll, engine.ContentStructure, engine.ContentDataReplace, engine.ContentDataAppend:
	default:
		return nil, fmt.Errorf("%w: unknown content %d", ErrInvalidRequest, req.Content)
	}
	from, e, err := c.checkReading(req.From, req.reading())
	if err != nil {
		return nil, err
	}
	req.From = from
	if err := checkRecipients(req.EncryptFor); err != nil {
		return nil, err
	}
	if err := checkJobs(req.Jobs); err != nil {
		return nil, err
	}
	switch to := req.To.(type) {
	case ToFile:
		return e, c.checkFile(from, to, req.Content)
	case ToDatabase:
		if to.Target.Kind != from.Kind {
			return nil, fmt.Errorf("%w: a transfer from %s to %s; both ends must be the same engine",
				engine.ErrUnsupported, from.Kind, to.Target.Kind)
		}
		if to.Target, _, err = c.checkWriting(to.Target, from.Database, to.CreateDatabase); err != nil {
			return nil, err
		}
		if c.sameDatabase(from, to.Target) {
			return nil, ErrSameDatabase
		}
		req.To = to
	case nil:
		return nil, fmt.Errorf("%w: no destination", ErrInvalidRequest)
	default:
		return nil, fmt.Errorf("%w: unknown destination %T", ErrInvalidRequest, req.To)
	}
	if req.recovers() {
		return e, c.requireNoDir(req.RecoveryDir)
	}
	return e, nil
}

func (c *Client) checkFile(from engine.Target, to ToFile, content engine.Content) error {
	switch {
	case to.Path == "":
		return fmt.Errorf("%w: no file to write", ErrInvalidRequest)
	case content == engine.ContentDataAppend:
		return fmt.Errorf("%w: rows are appended to tables, and a file has none", ErrInvalidRequest)
	case from.Address.Path != "" && (c.samePath(from.Address.Path, to.Path) || c.samePath(from.Address.Path, to.Path+partialSuffix)):
		return fmt.Errorf("%w: %s is the source's own file", ErrSameDatabase, to.Path)
	}
	return nil
}

// Run carries out the transfer: what is pending first, then the plan.
// When steps fail it returns the result and an error wrapping
// ErrTransferFailed and a *Failure. The result is nil when it failed before
// anything was backed up or moved. A file the transfer writes into is
// replaced only when it finishes, or when ContinueOnError was set.
func (j *Job) Run(ctx context.Context, onEvent func(engine.Event)) (*TransferResult, error) {
	if err := j.start("transfer", j.From); err != nil {
		return nil, err
	}
	result, err := j.run(ctx, onEvent)
	return result, opError("transfer", j.req.From, err)
}

func (j *Job) run(ctx context.Context, onEvent func(engine.Event)) (*TransferResult, error) {
	if err := j.src.tools.err; err != nil {
		return nil, err
	}
	if j.dst != nil && j.dst.tools.err != nil {
		return nil, j.dst.tools.err
	}
	clock := j.c.rt.Clock()
	start := clock.Now()
	result := &TransferResult{From: j.From, To: j.To, Jobs: j.jobs, Notices: slices.Clone(j.Notices)}
	err := j.move(ctx, result, onEvent)
	if err != nil && result.Recovery == nil && result.Steps == nil {
		return nil, err
	}
	result.Elapsed = clock.Now().Sub(start)
	return result, err
}

// move does what the job has to do, and puts what it did into result.
func (j *Job) move(ctx context.Context, result *TransferResult, onEvent func(engine.Event)) error {
	if err := j.checkRecovery(ctx); err != nil {
		return err
	}
	if j.recovery != nil {
		recovery, err := j.recovery.Run(ctx, recoveryEvents(onEvent))
		if err != nil {
			return fmt.Errorf("backing up what %s would lose, before anything is written: %w", j.To, err)
		}
		result.Recovery = recovery
		if j.req.OnRecovery != nil {
			if err := j.req.OnRecovery(recovery); err != nil {
				return fmt.Errorf("keeping the backup of what %s would lose, before anything is written: %w", j.To, err)
			}
		}
	}
	planner := j.src.engine.Planner()
	opts := job.Options{
		Steps: j.src.plan.Steps, Files: j.files, Source: job.Dumps{Paths: j.src.tools.paths},
		Jobs: j.jobs, ContinueOnError: j.req.ContinueOnError, ReduceError: planner.ReduceError, OnEvent: onEvent,
	}
	if j.dst == nil {
		return j.moveIntoFile(ctx, opts, result)
	}
	created, err := j.dst.create(ctx, j.c, j.sc, j.like)
	if err != nil {
		return err
	}
	result.Notices = append(result.Notices, created...)
	opts.Sink = j.dst.sink()
	ran, err := j.c.runSteps(ctx, opts, ErrTransferFailed)
	result.Steps, result.Bytes = ran.Steps, ran.Bytes
	return err
}

// partialSuffix ends the name of a dump file that is being written.
const partialSuffix = ".partial"

// moveIntoFile runs the plan into the job's file. It is written under
// another name and takes its own once it is whole: a dump that stops part
// way looks like a whole one, and what the file held before is worth more.
// A caller who asked to carry on gets what there is.
func (j *Job) moveIntoFile(ctx context.Context, opts job.Options, result *TransferResult) error {
	rt := j.c.rt
	if err := rt.Mkdir(filepath.Dir(j.file), 0o755, true); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(j.file), err)
	}
	path := j.file + partialSuffix
	if info, err := rt.Stat(j.file, true); err == nil && !info.Mode().IsRegular() {
		// A device or a pipe is written to, not replaced.
		path = j.file
	}
	w, err := j.createFile(path)
	if err != nil {
		return err
	}
	opts.Sink = job.Writer{W: w}
	ran, err := j.c.runSteps(ctx, opts, ErrTransferFailed)
	result.Steps, result.Bytes = ran.Steps, ran.Bytes
	closeErr := w.Close()
	if closeErr != nil {
		closeErr = fmt.Errorf("writing %s: %w", j.file, closeErr)
	}
	switch {
	case path == j.file:
	case closeErr != nil || (err != nil && !j.req.ContinueOnError):
		_ = rt.Remove(path, false)
	default:
		closeErr = rt.Rename(path, j.file)
	}
	return errors.Join(err, closeErr)
}

// createFile makes the file at path, compressed as the name of the job's
// file says. Closing it closes both.
func (j *Job) createFile(path string) (io.WriteCloser, error) {
	rt := j.c.rt
	file, err := rt.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("creating %s: %w", path, err)
	}
	compressed, err := archive.ForFile(j.file).Writer(file)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return compressedFile{compressed, file}, nil
}

// compressedFile is a file written through a compressor.
type compressedFile struct {
	io.WriteCloser
	file io.Closer
}

func (f compressedFile) Close() error { return errors.Join(f.WriteCloser.Close(), f.file.Close()) }

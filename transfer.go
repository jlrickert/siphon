package siphon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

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
	// triggers, and its routines or events when those are replaced. The
	// directory must not exist. No backup is taken, and the directory is not
	// looked at, when there is nothing to lose: the destination holds none
	// of them, it is missing, it is a file, or rows are only appended.
	RecoveryDir string
	// Guard, when set, may refuse what the selection came to.
	Guard Guard
}

// Action is something a job does besides moving data, which a dry run
// reports instead.
type Action struct {
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	Text    string `json:"text"`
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
	From string `json:"from"`
	To   string `json:"to"`
	// Steps are the plan, in the order its steps run.
	Steps []engine.Step `json:"steps"`
	// Notices are what a person should know before it runs.
	Notices []engine.Notice `json:"notices,omitempty"`
	// Pending are what Run does before moving anything.
	Pending []Action `json:"pending,omitempty"`
	// Jobs is how many steps will run at once.
	Jobs int `json:"jobs"`
	// Recovery describes the backup Run takes first of what the destination
	// would lose (TransferRequest.RecoveryDir); nil when none is taken. It is
	// only a description: the backup is the transfer's to run.
	Recovery *RecoveryPlan `json:"recovery,omitempty"`

	recovery *BackupJob
	c        *Client
	engine   engine.Engine
	sc       *scope.Scope
	req      TransferRequest
	planner  engine.Planner
	plan     *engine.DumpPlan
	dumps    map[string]string
	toolErr  error
	dst      *destination
	like     engine.Database
	file     string

	mu   sync.Mutex
	used bool
}

// TransferResult is what a transfer did.
type TransferResult struct {
	From string `json:"from"`
	To   string `json:"to"`
	Jobs int    `json:"jobs"`
	// Steps are the outcomes of the plan's steps, in plan order.
	Steps []StepOutcome `json:"steps"`
	// Notices are the job's, and what running it added.
	Notices []engine.Notice `json:"notices,omitempty"`
	// Bytes is what moved, uncompressed.
	Bytes   int64         `json:"bytes"`
	Elapsed time.Duration `json:"elapsed"`
	// Recovery is the backup taken first of what the destination lost; nil
	// when none was taken.
	Recovery *BackupResult `json:"recovery,omitempty"`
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
	from, to, e, err := c.checkTransfer(&req)
	if err != nil {
		return nil, err
	}
	caps := e.Caps()
	if err := c.requireFile(from, caps); err != nil {
		return nil, err
	}
	j := &Job{c: c, engine: e, sc: scope.New(c.rt), req: req, planner: e.Planner(), From: from.Label()}
	defer func() {
		if err != nil {
			_ = j.sc.Close()
		}
	}()

	purpose := "transfer " + databaseName(from) + " from " + from.Label()
	switch dst := req.To.(type) {
	case ToDatabase:
		j.To = to.Label()
		purpose += " to " + to.Label()
	case ToFile:
		j.To, j.file = dst.Path, dst.Path
		purpose += " into a file"
	}

	srcNeed := engine.Need{Database: from.Database, Tools: true, ToolSocket: e.ToolSocket(from.Address.Port), Purpose: purpose}
	src, err := c.openSource(ctx, j.sc, e, from, srcNeed, req.Selection, req.Rows, req.Content, req.Read, req.KeepDefiner)
	if err != nil {
		return nil, err
	}
	spec := src.spec
	if err := req.Guard.checkSource(src); err != nil {
		return nil, err
	}
	j.Notices = append(j.Notices, src.notices...)

	if dst, ok := req.To.(ToDatabase); ok {
		if j.dst, err = c.openDestination(ctx, j.sc, e, to, dst.CreateDatabase, purpose); err != nil {
			return nil, err
		}
		if !req.Content.Structure() {
			if err := j.dst.requireTables(spec); err != nil {
				return nil, err
			}
		}
		if j.dst.missing {
			j.Pending = append(j.Pending, Action{
				Kind: ActionCreateDatabase, Subject: databaseName(to),
				Text: fmt.Sprintf("database %s does not exist on %s and will be created", databaseName(to), to.Label()),
			})
			if caps.Servers {
				j.like = describeDatabase(ctx, src.session, from.Database)
			}
		}
	}

	if err := c.planSource(ctx, src); err != nil {
		return nil, err
	}
	j.plan, j.dumps, j.toolErr = src.plan, src.dumps, src.toolErr
	j.Steps, j.Jobs = j.plan.Steps, c.jobCount(req, caps)
	j.Notices = append(j.Notices, src.planNotices...)
	if j.dst != nil {
		loader, err := j.planner.Loader(j.dst.access)
		if err != nil {
			return nil, err
		}
		if _, err := mergeFiles(j.plan.Files, loader.Files); err != nil {
			return nil, err
		}
		j.Notices = append(j.Notices, loader.Notices...)
		if _, err := c.findTool(e, loader.Call.Tool, to.Tools); err != nil {
			j.toolMissing(loader.Call.Tool, err)
		}
	}
	if recovers(req) && !j.dst.missing {
		if j.recovery, err = c.prepareRecovery(ctx, j, spec); err != nil {
			return nil, fmt.Errorf("planning the backup of what %s would lose: %w", to.Label(), err)
		}
		if j.recovery != nil {
			j.Recovery = j.recovery.plan()
			j.Pending = append(j.Pending, Action{
				Kind: ActionRecoveryBackup, Subject: req.RecoveryDir,
				Text: fmt.Sprintf("what %s holds that the transfer replaces will be backed up into %s first", to.Label(), req.RecoveryDir),
			})
		}
	}
	return j, nil
}

func (j *Job) toolMissing(tool string, err error) {
	for _, n := range j.Notices {
		if n.Code == NoticeToolMissing && n.Subject == tool {
			return
		}
	}
	if j.toolErr == nil {
		j.toolErr = err
	}
	j.Notices = append(j.Notices, toolMissingNotice(tool, err))
}

// checkTransfer refuses a request that cannot be carried out, before
// anything connects, and settles its targets: their engine's default port,
// and the destination's database when it names none. It returns the
// source and the destination targets (the zero Target for a file) and the
// engine.
func (c *Client) checkTransfer(req *TransferRequest) (from, to engine.Target, e engine.Engine, err error) {
	from, e, err = c.prepareTarget(req.From)
	if err != nil {
		return from, to, nil, err
	}
	caps := e.Caps()
	if err := requireDatabase(from, caps); err != nil {
		return from, to, nil, err
	}
	switch req.Content {
	case engine.ContentAll, engine.ContentStructure, engine.ContentDataReplace, engine.ContentDataAppend:
	default:
		return from, to, nil, fmt.Errorf("%w: unknown content %d", ErrInvalidRequest, req.Content)
	}
	if req.Jobs < 0 {
		return from, to, nil, fmt.Errorf("%w: jobs must not be negative", ErrInvalidRequest)
	}
	if err := checkRead(req.Read, caps, from, req.Rows); err != nil {
		return from, to, nil, err
	}
	if req.KeepDefiner && !caps.Definers {
		return from, to, nil, fmt.Errorf("%w: %s objects have no definers to keep", engine.ErrUnsupported, from.Kind)
	}
	if err := checkSelection(req.Selection, req.Content, req.Rows); err != nil {
		return from, to, nil, err
	}

	if recovers(*req) {
		if err := c.requireNoDir(req.RecoveryDir); err != nil {
			return from, to, nil, err
		}
	}
	switch dst := req.To.(type) {
	case ToFile:
		if dst.Path == "" {
			return from, to, nil, fmt.Errorf("%w: no file to write", ErrInvalidRequest)
		}
		if req.Content == engine.ContentDataAppend {
			return from, to, nil, fmt.Errorf("%w: rows are appended to tables, and a file has none", ErrInvalidRequest)
		}
		if from.Address.Path != "" && c.samePath(from.Address.Path, dst.Path) {
			// The file is emptied before the dump reads it.
			return from, to, nil, fmt.Errorf("%w: %s is the source's own file", ErrSameDatabase, dst.Path)
		}
	case ToDatabase:
		to = dst.Target
		if to.Kind != from.Kind {
			return from, to, nil, fmt.Errorf("%w: a transfer from %s to %s; both ends must be the same engine",
				engine.ErrUnsupported, from.Kind, to.Kind)
		}
		if caps.Servers && to.Database == "" {
			to.Database = from.Database
		}
		if to, _, err = c.prepareTarget(to); err != nil {
			return from, to, nil, err
		}
		if to.Policy.ReadOnly {
			return from, to, nil, fmt.Errorf("%w: %s is read-only and cannot be written to", ErrReadOnly, to.Label())
		}
		if dst.CreateDatabase && !caps.CreateDatabase {
			return from, to, nil, fmt.Errorf("%w: %s cannot create a database", engine.ErrUnsupported, to.Kind)
		}
		if sameDatabase(from, to) || (from.Address.Path != "" && to.Address.Path != "" && c.samePath(from.Address.Path, to.Address.Path)) {
			return from, to, nil, ErrSameDatabase
		}
		dst.Target = to
		req.To = dst
	case nil:
		return from, to, nil, fmt.Errorf("%w: no destination", ErrInvalidRequest)
	default:
		return from, to, nil, fmt.Errorf("%w: unknown destination %T", ErrInvalidRequest, req.To)
	}
	req.From = from
	return from, to, e, nil
}

// checkRead refuses a way of reading the source the engine cannot honour.
func checkRead(read engine.Read, caps engine.Caps, from engine.Target, rows Rows) error {
	switch r := read.(type) {
	case nil:
	case engine.PerTable:
		if r.Lock && !caps.Lock {
			return fmt.Errorf("%w: %s cannot lock the tables it reads", engine.ErrUnsupported, from.Kind)
		}
		if r.Lock && from.Policy.ReadOnly {
			return fmt.Errorf("%w: %s is read-only, and locking its tables would hold up everything that writes to them",
				ErrReadOnly, from.Label())
		}
		if r.ChunkRows < 0 {
			return fmt.Errorf("%w: chunk rows must not be negative", ErrInvalidRequest)
		}
		if r.ChunkRows > 0 && !caps.ParallelData {
			return fmt.Errorf("%w: %s moves rows one table at a time, so there is nothing to split them for", engine.ErrUnsupported, from.Kind)
		}
	case engine.Snapshot:
		if !caps.Snapshot {
			return fmt.Errorf("%w: %s cannot read a snapshot", engine.ErrUnsupported, from.Kind)
		}
		if !rows.IsZero() {
			return fmt.Errorf("%w: rows cannot be filtered in a snapshot", ErrInvalidRequest)
		}
	default:
		return fmt.Errorf("%w: unknown read %T", ErrInvalidRequest, read)
	}
	return nil
}

// jobCount settles how many steps run at once. One file is written in
// order, a snapshot is one step, and an engine without parallel data has
// one writer.
func (c *Client) jobCount(req TransferRequest, caps engine.Caps) int {
	_, toFile := req.To.(ToFile)
	_, snapshot := req.Read.(engine.Snapshot)
	if toFile || snapshot || !caps.ParallelData {
		return 1
	}
	return job.Jobs(req.Jobs)
}

// mergeFiles puts the private files of a dump and a load together.
func mergeFiles(sets ...map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for _, set := range sets {
		for name, content := range set {
			if existing, ok := out[name]; ok && existing != content {
				return nil, fmt.Errorf("two plan files are called %s", name)
			}
			out[name] = content
		}
	}
	return out, nil
}

// Run carries out the transfer: what is pending first, then the plan.
// When steps fail it returns the result and an error wrapping
// ErrTransferFailed and a *Failure. A file the transfer was writing is
// removed when it does not finish, unless ContinueOnError was set.
func (j *Job) Run(ctx context.Context, onEvent func(engine.Event)) (*TransferResult, error) {
	j.mu.Lock()
	if j.used {
		j.mu.Unlock()
		return nil, &OpError{Op: "transfer", Target: j.From, Err: ErrJobUsed}
	}
	j.used = true
	j.mu.Unlock()

	result, err := j.run(ctx, onEvent)
	return result, opError("transfer", j.req.From, err)
}

func (j *Job) run(ctx context.Context, onEvent func(engine.Event)) (*TransferResult, error) {
	rt := j.c.rt
	start := rt.Clock().Now()
	if j.toolErr != nil {
		return nil, j.toolErr
	}
	result := &TransferResult{From: j.From, To: j.To, Jobs: j.Jobs, Notices: append([]engine.Notice(nil), j.Notices...)}

	var sink job.Sink
	files := j.plan.Files
	var closeOut func(failed bool) error
	if j.recovery != nil {
		recovery, err := j.recovery.Run(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("backing up what %s would lose, before anything is written: %w", j.To, err)
		}
		result.Recovery = recovery
	}
	if j.dst != nil {
		if j.dst.missing {
			created, err := j.dst.create(ctx, j.c, j.sc, j.like)
			if err != nil {
				return nil, fmt.Errorf("creating %s: %w", databaseName(j.dst.target), err)
			}
			result.Notices = append(result.Notices, created...)
		}
		loader, err := j.planner.Loader(j.dst.access)
		if err != nil {
			return nil, err
		}
		path, err := j.c.findTool(j.engine, loader.Call.Tool, j.dst.target.Tools)
		if err != nil {
			return nil, err
		}
		if files, err = mergeFiles(j.plan.Files, loader.Files); err != nil {
			return nil, err
		}
		sink = job.Load{Call: loader.Call, Path: path}
	} else {
		out, closer, err := j.openFile()
		if err != nil {
			return nil, err
		}
		sink, closeOut = job.Writer{W: out}, closer
	}

	run, runErr := job.Run(ctx, rt, job.Options{
		Steps: j.plan.Steps, Files: files,
		Source:          job.Dumps{Paths: j.dumps, Rewrite: j.planner.Rewrite},
		Sink:            sink,
		Jobs:            j.Jobs,
		ContinueOnError: j.req.ContinueOnError,
		ReduceError:     j.planner.ReduceError,
		OnEvent:         onEvent,
	})
	if run != nil {
		result.Steps, result.Bytes = run.Steps, run.Bytes
	}
	err := runErr
	if err == nil && run != nil {
		if failure := run.Err(); failure != nil {
			err = fmt.Errorf("%w: %w", ErrTransferFailed, failure)
		}
	}
	if closeOut != nil {
		// A dump that stops part way looks like a whole one: do not leave it.
		err = errors.Join(err, closeOut(err != nil && !j.req.ContinueOnError))
	}
	result.Elapsed = rt.Clock().Now().Sub(start)
	return result, err
}

// openFile opens the file a transfer writes, compressed as its name says,
// and returns it and the function that closes it, and removes it when the
// transfer failed.
func (j *Job) openFile() (io.Writer, func(failed bool) error, error) {
	rt := j.c.rt
	if dir := filepath.Dir(j.file); dir != "" {
		if err := rt.Mkdir(dir, 0o755, true); err != nil {
			return nil, nil, fmt.Errorf("creating %s: %w", dir, err)
		}
	}
	file, err := rt.OpenFile(j.file, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("creating %s: %w", j.file, err)
	}
	compressed, err := archive.ForFile(j.file).Writer(file)
	if err != nil {
		_ = file.Close()
		_ = rt.Remove(j.file, false)
		return nil, nil, err
	}
	return compressed, func(failed bool) error {
		err := errors.Join(compressed.Close(), file.Close())
		if failed {
			_ = rt.Remove(j.file, false)
			return nil
		}
		return err
	}, nil
}

// recovers reports whether req may take a recovery backup: it names a
// directory for one, writes into a database, and replaces what is there.
// Rows only appended replace nothing, and a file has no database to keep.
func recovers(req TransferRequest) bool {
	_, toDatabase := req.To.(ToDatabase)
	return req.RecoveryDir != "" && toDatabase && req.Content != engine.ContentDataAppend
}

// requireNoDir refuses a directory to be made that is there already.
func (c *Client) requireNoDir(dir string) error {
	if _, err := c.rt.Stat(dir, false); err == nil {
		return fmt.Errorf("%w: %s", ErrBackupExists, dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Close lets go of everything the job holds open: sessions, links, private
// directories. A job that is closed cannot run.
func (j *Job) Close() error {
	j.mu.Lock()
	j.used = true
	j.mu.Unlock()
	return j.sc.Close()
}

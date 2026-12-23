package siphon

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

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
	// A backup with a unit that belongs to the whole selection
	// (engine.CoverAll, as a snapshot's) can only be restored whole:
	// ErrRestoreWhole.
	Selection Selection
	// Force restores into a database that is not empty. What the backup
	// holds replaces what is there of the same name. Without it such a
	// database is ErrNotEmpty.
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
	From string `json:"from"`
	To   string `json:"to"`
	// Manifest describes the backup.
	Manifest *archive.Manifest `json:"manifest"`
	// Steps are the units restored, in the order they load.
	Steps   []engine.Step   `json:"steps"`
	Notices []engine.Notice `json:"notices,omitempty"`
	// Pending are what Run does before loading anything.
	Pending []Action `json:"pending,omitempty"`
	// Jobs is how many steps will load at once.
	Jobs int `json:"jobs"`

	c       *Client
	engine  engine.Engine
	sc      *scope.Scope
	req     RestoreRequest
	units   []archive.Unit
	dst     *destination
	toolErr error

	mu   sync.Mutex
	used bool
}

// RestoreResult is what a restore did.
type RestoreResult struct {
	From string `json:"from"`
	To   string `json:"to"`
	Jobs int    `json:"jobs"`
	// Steps are the outcomes of the restore's steps, in order.
	Steps   []StepOutcome   `json:"steps"`
	Notices []engine.Notice `json:"notices,omitempty"`
	// Bytes is what was loaded, uncompressed.
	Bytes   int64         `json:"bytes"`
	Elapsed time.Duration `json:"elapsed"`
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
	if req.Jobs < 0 {
		return nil, fmt.Errorf("%w: jobs must not be negative", ErrInvalidRequest)
	}
	manifest, err := archive.ReadManifest(c.rt, req.Dir)
	if err != nil {
		return nil, err
	}
	to, e, err := c.checkRestore(req, manifest)
	if err != nil {
		return nil, err
	}
	units, err := restoreUnits(manifest, req.Selection)
	if err != nil {
		return nil, err
	}
	if err := req.Guard.checkUnits(manifest, units); err != nil {
		return nil, err
	}
	if err := archive.Verify(ctx, c.rt, req.Dir, manifest); err != nil {
		return nil, err
	}

	caps := e.Caps()
	j := &RestoreJob{
		From: req.Dir, To: to.Label(), Manifest: manifest,
		c: c, engine: e, sc: scope.New(c.rt), req: req, units: units,
	}
	defer func() {
		if err != nil {
			_ = j.sc.Close()
		}
	}()
	purpose := fmt.Sprintf("restore backup %s into %s on %s", manifest.Name, databaseName(to), to.Label())
	if j.dst, err = c.openDestination(ctx, j.sc, e, to, req.CreateDatabase, purpose); err != nil {
		return nil, err
	}
	inv := j.dst.inventory
	if holds := len(inv.Tables) + len(inv.Views) + len(inv.Routines) + len(inv.Events); holds > 0 && !req.Force {
		return nil, fmt.Errorf("%w: %s already holds %d tables and %d other objects; a restore replaces those the backup also holds, and is forced to",
			ErrNotEmpty, to.Label(), len(inv.Tables), holds-len(inv.Tables))
	}
	if j.dst.missing {
		j.Pending = append(j.Pending, Action{
			Kind: ActionCreateDatabase, Subject: databaseName(to),
			Text: fmt.Sprintf("database %s does not exist on %s and will be created", databaseName(to), to.Label()),
		})
	}

	if manifest.Partial {
		j.Notices = append(j.Notices, engine.Notice{Code: NoticeBackupPartial, Text: partialText(manifest)})
	}
	session := j.dst.session
	if session == nil {
		session = j.dst.server
	}
	if session != nil {
		if version, err := session.Version(ctx); err == nil && olderVersion(version, manifest.ServerVersion) {
			j.Notices = append(j.Notices, engine.Notice{Code: NoticeOlderServer, Subject: to.Label(), Text: fmt.Sprintf(
				"the backup was taken from a newer server (%s) than %s (%s); it may use what this one lacks",
				manifest.ServerVersion, to.Label(), version)})
		}
	}

	for _, unit := range units {
		j.Steps = append(j.Steps, engine.Step{
			Phase: unit.Phase, Covers: unit.Covers, Chunk: unit.Chunk,
			Cleanup: unit.Cleanup, Parallel: unit.Parallel && caps.ParallelData, Estimate: unit.Bytes,
		})
	}
	j.Jobs = 1
	if caps.ParallelData {
		j.Jobs = job.Jobs(req.Jobs)
	}

	loader, err := e.Planner().Loader(j.dst.access)
	if err != nil {
		return nil, err
	}
	j.Notices = append(j.Notices, loader.Notices...)
	if _, err := c.findTool(e, loader.Call.Tool, to.Tools); err != nil {
		j.toolErr = err
		j.Notices = append(j.Notices, toolMissingNotice(loader.Call.Tool, err))
	}
	return j, nil
}

// checkRestore refuses a destination a backup cannot be restored into,
// before anything connects, and settles it: the engine's default port, and
// the backup's database when it names none.
func (c *Client) checkRestore(req RestoreRequest, m *archive.Manifest) (engine.Target, engine.Engine, error) {
	to := req.To
	if to.Kind != m.Engine {
		return to, nil, fmt.Errorf("%w: the backup is of a %s database, and %s is %s", engine.ErrUnsupported, m.Engine, to.Label(), to.Kind)
	}
	e, err := c.Engine(to.Kind)
	if err != nil {
		return to, nil, err
	}
	caps := e.Caps()
	if caps.Servers && to.Database == "" {
		to.Database = m.Database
	}
	if to, _, err = c.prepareTarget(to); err != nil {
		return to, nil, err
	}
	if err := requireDatabase(to, caps); err != nil {
		return to, nil, err
	}
	if to.Policy.ReadOnly {
		return to, nil, fmt.Errorf("%w: %s is read-only and cannot be restored into", ErrReadOnly, to.Label())
	}
	if req.CreateDatabase && !caps.CreateDatabase {
		return to, nil, fmt.Errorf("%w: %s cannot create a database", engine.ErrUnsupported, to.Kind)
	}
	return to, e, nil
}

// restoreUnits returns the units of m that sel keeps, in the order they
// are restored.
func restoreUnits(m *archive.Manifest, sel Selection) ([]archive.Unit, error) {
	if err := checkSelection(sel, engine.ContentAll, Rows{}); err != nil {
		return nil, err
	}
	if wholeSelection(sel) {
		return m.Units, nil
	}
	if m.WholeOnly() {
		what := "keeps what it holds in a unit that belongs to all of it"
		if m.Snapshot {
			what = "is one snapshot"
		}
		return nil, fmt.Errorf("%w: the backup %s, as %s dumps it", ErrRestoreWhole, what, m.Engine)
	}
	var keep func(archive.Unit) bool
	switch s := sel.(type) {
	case Objects:
		include, _ := compilePatterns(s.Tables)
		exclude, _ := compilePatterns(s.Exclude)
		scoped := len(include) > 0
		chosen := map[string]bool{}
		for _, table := range m.Tables {
			// Evaluate both, so every pattern that matches is marked used.
			in := matchAny(include, table) || !scoped
			out := matchAny(exclude, table)
			chosen[table.String()] = in && !out
		}
		for _, pattern := range include {
			if !pattern.used {
				return nil, fmt.Errorf("%w: the backup has no table matching %s", ErrNoSuchObject, pattern.pattern)
			}
		}
		// What belongs to no one table goes when tables are named, unless
		// asked for.
		whole := func(inc Include) bool { return inc == IncludeYes || (inc == IncludeAuto && !scoped) }
		keep = func(u archive.Unit) bool {
			switch u.Covers.Kind {
			case engine.CoverTable:
				return chosen[u.Covers.Table]
			case engine.CoverTriggers:
				if s.Triggers == IncludeNo {
					return false
				}
				if u.Covers.Table != "" {
					return chosen[u.Covers.Table]
				}
				return whole(s.Triggers)
			case engine.CoverViews:
				return whole(s.Views)
			case engine.CoverRoutines:
				return whole(s.Routines)
			case engine.CoverEvents:
				return whole(s.Events)
			}
			return false
		}
	case Only:
		kinds := map[engine.CoverKind]bool{}
		for _, kind := range s.Kinds {
			kinds[coverKind(kind)] = true
		}
		if kinds[engine.CoverViews] && len(s.Exclude) > 0 {
			return nil, fmt.Errorf("%w: a backup keeps its views together, so they are restored together, and none can be excluded", ErrInvalidRequest)
		}
		exclude, _ := compilePatterns(s.Exclude)
		keep = func(u archive.Unit) bool {
			if !kinds[u.Covers.Kind] {
				return false
			}
			return u.Covers.Kind != engine.CoverTriggers || !matchAny(exclude, engine.Object{Name: u.Covers.Table})
		}
	default:
		return nil, fmt.Errorf("%w: a restore cannot take a selection %T", ErrInvalidRequest, sel)
	}
	units := slices.DeleteFunc(slices.Clone(m.Units), func(u archive.Unit) bool { return !keep(u) })
	if len(units) == 0 {
		return nil, fmt.Errorf("%w: nothing in the backup matches the selection", ErrNoSuchObject)
	}
	return units, nil
}

// wholeSelection reports whether sel takes all there is.
func wholeSelection(sel Selection) bool {
	switch s := sel.(type) {
	case nil:
		return true
	case Objects:
		return len(s.Tables) == 0 && len(s.Exclude) == 0 &&
			s.Views != IncludeNo && s.Routines != IncludeNo && s.Events != IncludeNo && s.Triggers != IncludeNo
	}
	return false
}

// coverKind is the coverage of the units that hold a kind Only takes.
func coverKind(kind ObjectKind) engine.CoverKind {
	switch kind {
	case KindViews:
		return engine.CoverViews
	case KindRoutines:
		return engine.CoverRoutines
	case KindEvents:
		return engine.CoverEvents
	case KindTriggers:
		return engine.CoverTriggers
	}
	return ""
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

var versionNumbers = regexp.MustCompile(`^\D*(\d+)\.(\d+)`)

// olderVersion reports whether server version a is older than b, by major
// and minor number. It is false when either cannot be read.
func olderVersion(a, b string) bool {
	parse := func(version string) (major, minor int, ok bool) {
		match := versionNumbers.FindStringSubmatch(version)
		if match == nil {
			return 0, 0, false
		}
		major, _ = strconv.Atoi(match[1])
		minor, _ = strconv.Atoi(match[2])
		return major, minor, true
	}
	aMajor, aMinor, aOK := parse(a)
	bMajor, bMinor, bOK := parse(b)
	if !aOK || !bOK {
		return false
	}
	return aMajor < bMajor || (aMajor == bMajor && aMinor < bMinor)
}

// Run carries out the restore: it checks every file of the backup against
// the manifest again (ErrCorrupt), since one may have changed after
// preparing, then does what is pending, then loads each unit with the
// engine's load. When steps fail it returns the result and an error
// wrapping ErrRestoreFailed and a *Failure.
func (j *RestoreJob) Run(ctx context.Context, onEvent func(engine.Event)) (*RestoreResult, error) {
	j.mu.Lock()
	if j.used {
		j.mu.Unlock()
		return nil, &OpError{Op: "restore", Target: j.To, Err: ErrJobUsed}
	}
	j.used = true
	j.mu.Unlock()

	result, err := j.run(ctx, onEvent)
	return result, opError("restore", j.dst.target, err)
}

func (j *RestoreJob) run(ctx context.Context, onEvent func(engine.Event)) (*RestoreResult, error) {
	rt := j.c.rt
	start := rt.Clock().Now()
	if j.toolErr != nil {
		return nil, j.toolErr
	}
	// The files were checked when preparing, but a dry run or a question to
	// a person may have come between: check them again before anything is
	// made or loaded, so a file changed since is never loaded.
	if err := archive.Verify(ctx, rt, j.From, j.Manifest); err != nil {
		return nil, err
	}
	result := &RestoreResult{From: j.From, To: j.To, Jobs: j.Jobs, Notices: append([]engine.Notice(nil), j.Notices...)}
	if j.dst.missing {
		created, err := j.dst.create(ctx, j.c, j.sc, engine.Database{})
		if err != nil {
			return nil, fmt.Errorf("creating %s: %w", databaseName(j.dst.target), err)
		}
		result.Notices = append(result.Notices, created...)
	}
	planner := j.engine.Planner()
	loader, err := planner.Loader(j.dst.access)
	if err != nil {
		return nil, err
	}
	path, err := j.c.findTool(j.engine, loader.Call.Tool, j.dst.target.Tools)
	if err != nil {
		return nil, err
	}
	run, err := job.Run(ctx, rt, job.Options{
		Steps: j.Steps, Files: loader.Files,
		Source:          &unitSource{rt: rt, dir: j.From, manifest: j.Manifest, units: j.units},
		Sink:            job.Load{Call: loader.Call, Path: path},
		Jobs:            j.Jobs,
		ContinueOnError: j.req.ContinueOnError,
		ReduceError:     planner.ReduceError,
		OnEvent:         onEvent,
	})
	if run != nil {
		result.Steps, result.Bytes = run.Steps, run.Bytes
		if failure := run.Err(); err == nil && failure != nil {
			err = fmt.Errorf("%w: %w", ErrRestoreFailed, failure)
		}
	}
	result.Elapsed = rt.Clock().Now().Sub(start)
	return result, err
}

// Close lets go of everything the job holds open: sessions, links, private
// directories. A job that is closed cannot run.
func (j *RestoreJob) Close() error {
	j.mu.Lock()
	j.used = true
	j.mu.Unlock()
	return j.sc.Close()
}

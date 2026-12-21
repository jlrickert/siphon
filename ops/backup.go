package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
)

// BackupRequest backs up a database, or part of one, into a new directory.
type BackupRequest struct {
	From string `json:"from" yaml:"-" jsonschema:"the database to back up: NAME, NAME:DATABASE or a URL"`
	Reach
	// Name names the backup in the backup directory. Empty names it by
	// backup_name_format.
	Name string `json:"name,omitempty" yaml:"-" jsonschema:"the backup's name in the backup directory; by default <connection>-<database>-<date>-<time>, or as backup_name_format says"`
	// Dir is the directory to make for the backup instead of one in the
	// backup directory.
	Dir string `json:"dir,omitempty" yaml:"-" flag:"to" jsonschema:"the directory to make for the backup, instead of one in the backup directory"`

	Selection

	Compress    string `json:"compress,omitempty" yaml:"-" jsonschema:"compression of the backup's files: zstd (the default), gzip or none"`
	KeepDefiner bool   `json:"keep_definer,omitempty" yaml:"-" jsonschema:"keep each object's definer; a restore then needs the right to set it"`
	Snapshot    bool   `json:"snapshot,omitempty" yaml:"-" jsonschema:"read the source in one transaction: no row filters, restored only whole"`
	Lock        bool   `json:"lock,omitempty" yaml:"-" jsonschema:"lock each table while it is read"`
	Jobs        int    `json:"jobs,omitempty" yaml:"-" short:"j" jsonschema:"steps to read at once; 0 chooses"`
	ChunkRows   int64  `json:"chunk_rows,omitempty" yaml:"-" jsonschema:"split tables larger than this many rows; 0 is 100000, -1 never"`
	DryRun      bool   `json:"dry_run,omitempty" yaml:"-" short:"n" jsonschema:"plan it and say what would be done, and do nothing"`
}

// BackupResult is what a backup did, or in a dry run would do.
type BackupResult struct {
	From string `json:"from"`
	Dir  string `json:"dir"`
	Report
	// Backup describes the finished backup; nil in a dry run or when it
	// failed.
	Backup *BackupSummary `json:"backup,omitempty"`
}

// BackupSummary is a backup as a list shows it.
type BackupSummary struct {
	Name      string      `json:"name"`
	Dir       string      `json:"dir"`
	CreatedAt time.Time   `json:"created_at"`
	Engine    engine.Kind `json:"engine"`
	Source    string      `json:"source"`
	Database  string      `json:"database,omitempty"`
	Tables    int         `json:"tables"`
	Files     int         `json:"files"`
	// Size is what the files take; Bytes the SQL they hold.
	Size     int64 `json:"size"`
	Bytes    int64 `json:"bytes"`
	Snapshot bool  `json:"snapshot"`
	Partial  bool  `json:"partial"`
}

func summary(dir string, m *archive.Manifest) *BackupSummary {
	return &BackupSummary{
		Name: m.Name, Dir: dir, CreatedAt: m.CreatedAt, Engine: m.Engine, Source: m.Source, Database: m.Database,
		Tables: len(m.Tables), Files: len(m.Units), Size: m.Size(), Bytes: m.Bytes(), Snapshot: m.Snapshot, Partial: m.Partial,
	}
}

// Backup backs up a database into a new directory: in the backup directory
// by its name, or where Dir says. It writes only that directory and is
// always allowed.
func (o *Ops) Backup(ctx context.Context, inv Invocation, req BackupRequest) (*BackupResult, error) {
	result, err := o.backup(ctx, inv, req)
	return result, wrap(OpBackup, err)
}

func (o *Ops) backup(ctx context.Context, inv Invocation, req BackupRequest) (*BackupResult, error) {
	if req.From == "" {
		return nil, fmt.Errorf("%w: a backup needs from", errInvalid)
	}
	c, err := o.begin(inv)
	if err != nil {
		return nil, err
	}
	from, err := c.resolve(req.From, req.SSH, req.PasswordEnv)
	if err != nil {
		return nil, fmt.Errorf("from: %w", err)
	}
	e, err := o.engine(from.Kind)
	if err != nil {
		return nil, err
	}
	lib := siphon.BackupRequest{From: from, KeepDefiner: req.KeepDefiner, Jobs: req.Jobs}
	if lib.Compression, err = archive.ParseCompression(req.Compress); err != nil {
		return nil, fmt.Errorf("%w: compress: %w", errInvalid, err)
	}
	if lib.Read, err = readOf(req.Snapshot, req.Lock, req.ChunkRows, e.Caps()); err != nil {
		return nil, err
	}
	if lib.Selection, lib.Rows, err = c.selection(req.Selection); err != nil {
		return nil, err
	}
	switch {
	case req.Dir != "" && req.Name != "":
		return nil, fmt.Errorf("%w: dir is the backup's directory itself, and takes no name", errInvalid)
	case req.Dir != "":
		home, _ := o.rt.GetHome()
		lib.Dir = expandHome(req.Dir, home)
	case req.Name != "":
		if strings.ContainsAny(req.Name, `/\`) || req.Name == "." || req.Name == ".." {
			return nil, fmt.Errorf("%w: name %q: a backup's name is not a path (dir takes one)", errInvalid, req.Name)
		}
		lib.Dir = filepath.Join(c.root, req.Name)
	default:
		if lib.Dir, err = c.newBackupDir("", from); err != nil {
			return nil, err
		}
	}

	client, err := c.client()
	if err != nil {
		return nil, err
	}
	job, err := client.PrepareBackup(ctx, lib)
	if err != nil {
		return nil, err
	}
	defer func() { _ = job.Close() }()
	result := &BackupResult{From: job.From, Dir: job.Dir, Report: Report{
		DryRun: req.DryRun, Jobs: job.Jobs, Plan: planned(job.Steps), Notices: notices(job.Notices),
		Pending: []Action{}, Steps: []StepResult{},
	}}
	if req.DryRun {
		return result, nil
	}
	run, runErr := job.Run(ctx, inv.OnEvent)
	if run != nil {
		result.Steps, result.Bytes, result.Elapsed = outcomes(run.Steps), run.Bytes, Duration(run.Elapsed)
		result.Notices = notices(run.Notices)
		if run.Manifest != nil {
			result.Backup = summary(run.Dir, run.Manifest)
		}
	}
	return result, runErr
}

// BackupListRequest lists the backups in a directory.
type BackupListRequest struct {
	Dir string `json:"dir,omitempty" yaml:"-" flag:"-" jsonschema:"the directory to list; empty is the backup directory"`
}

// BackupListResult is the finished backups in a directory, newest first.
type BackupListResult struct {
	Dir     string          `json:"dir"`
	Backups []BackupSummary `json:"backups"`
}

// BackupList lists the finished backups directly inside a directory: the
// backup directory, which may not exist before the first backup, or one
// named, which must.
func (o *Ops) BackupList(ctx context.Context, inv Invocation, req BackupListRequest) (*BackupListResult, error) {
	result, err := o.backupList(ctx, inv, req)
	return result, wrap(OpBackupList, err)
}

func (o *Ops) backupList(ctx context.Context, inv Invocation, req BackupListRequest) (*BackupListResult, error) {
	c, err := o.begin(inv)
	if err != nil {
		return nil, err
	}
	dir := c.root
	if req.Dir != "" {
		home, _ := o.rt.GetHome()
		dir = expandHome(req.Dir, home)
		if _, err := o.rt.Stat(dir, true); err != nil {
			return nil, err
		}
	}
	client, err := c.client()
	if err != nil {
		return nil, err
	}
	entries, err := client.ListBackups(ctx, dir)
	if err != nil {
		return nil, err
	}
	result := &BackupListResult{Dir: dir, Backups: []BackupSummary{}}
	for _, entry := range entries {
		result.Backups = append(result.Backups, *summary(entry.Dir, entry.Manifest))
	}
	return result, nil
}

// BackupNames lists the backups in the backup directory by name, for
// completion.
func (o *Ops) BackupNames(ctx context.Context) []string {
	list, err := o.BackupList(ctx, Invocation{}, BackupListRequest{})
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(list.Backups))
	for _, b := range list.Backups {
		names = append(names, filepath.Base(b.Dir))
	}
	return names
}

// BackupVerifyRequest checks a backup's files against its manifest.
type BackupVerifyRequest struct {
	Backup string `json:"backup" yaml:"-" flag:"-" jsonschema:"the backup: its name in the backup directory, or its directory (a path with a /)"`
}

// BackupVerifyResult is a backup that was checked and is whole.
type BackupVerifyResult struct {
	BackupSummary
}

// BackupVerify checks every file of a backup against the size and checksum
// its manifest records.
func (o *Ops) BackupVerify(ctx context.Context, inv Invocation, req BackupVerifyRequest) (*BackupVerifyResult, error) {
	result, err := o.backupVerify(ctx, inv, req)
	return result, wrap(OpBackupVerify, err)
}

func (o *Ops) backupVerify(ctx context.Context, inv Invocation, req BackupVerifyRequest) (*BackupVerifyResult, error) {
	c, err := o.begin(inv)
	if err != nil {
		return nil, err
	}
	dir, err := c.backupDir(req.Backup)
	if err != nil {
		return nil, err
	}
	client, err := c.client()
	if err != nil {
		return nil, err
	}
	m, err := client.VerifyBackup(ctx, dir)
	if err != nil {
		return nil, err
	}
	return &BackupVerifyResult{*summary(dir, m)}, nil
}

// BackupExtractRequest writes a backup's SQL out.
type BackupExtractRequest struct {
	Backup string `json:"backup" yaml:"-" flag:"-" jsonschema:"the backup: its name in the backup directory, or its directory (a path with a /)"`
	// Output is a file to write; empty writes to the writer given.
	Output string `json:"output,omitempty" yaml:"-" short:"o" jsonschema:"the file to write; empty writes to standard output"`
}

// BackupExtractResult is what was written.
type BackupExtractResult struct {
	Dir    string `json:"dir"`
	Output string `json:"output,omitempty"`
	Bytes  int64  `json:"bytes"`
}

// BackupExtract writes the SQL of a backup, decompressed and in the order a
// restore loads it, to the file req names or to w. The backup is verified
// first, so nothing is written of one that is corrupt.
func (o *Ops) BackupExtract(ctx context.Context, inv Invocation, req BackupExtractRequest, w io.Writer) (*BackupExtractResult, error) {
	result, err := o.backupExtract(ctx, inv, req, w)
	return result, wrap(OpBackupExtract, err)
}

func (o *Ops) backupExtract(ctx context.Context, inv Invocation, req BackupExtractRequest, w io.Writer) (_ *BackupExtractResult, err error) {
	c, err := o.begin(inv)
	if err != nil {
		return nil, err
	}
	dir, err := c.backupDir(req.Backup)
	if err != nil {
		return nil, err
	}
	client, err := c.client()
	if err != nil {
		return nil, err
	}
	result := &BackupExtractResult{Dir: dir, Output: req.Output}
	if req.Output != "" {
		if _, err := client.VerifyBackup(ctx, dir); err != nil {
			return nil, err
		}
		file, err := o.rt.OpenFile(req.Output, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return nil, err
		}
		defer func() {
			err = errors.Join(err, file.Close())
			if err != nil {
				_ = o.rt.Remove(req.Output, false)
			}
		}()
		w = file
	}
	if w == nil {
		return nil, fmt.Errorf("%w: nowhere to write", errInvalid)
	}
	result.Bytes, err = client.ExtractBackup(ctx, dir, w)
	return result, err
}

// RestoreRequest loads a backup into a database.
type RestoreRequest struct {
	From string `json:"from" yaml:"-" jsonschema:"the backup: its name in the backup directory, or its directory (a path with a /)"`
	To   string `json:"to" yaml:"-" jsonschema:"the database to restore into: NAME, NAME:DATABASE or a URL; a server takes the backup's database"`
	Reach

	Tables  []string `json:"tables,omitempty" yaml:"-" flag:"table" short:"t" jsonschema:"restore only these tables: names, globs or /regular expressions/"`
	Exclude []string `json:"exclude,omitempty" yaml:"-" jsonschema:"tables to leave out, in the same forms"`
	Include []string `json:"include,omitempty" yaml:"-" jsonschema:"also restore these when tables are named: views, routines, events, triggers"`
	Skip    []string `json:"skip,omitempty" yaml:"-" jsonschema:"leave these out: views, routines, events, triggers"`
	Only    []string `json:"only,omitempty" yaml:"-" jsonschema:"restore just these and no tables: views, routines, events, triggers"`

	Force          bool   `json:"force,omitempty" yaml:"-" jsonschema:"restore into a database that is not empty; what the backup holds replaces what is there of the same name"`
	CreateDatabase bool   `json:"create_database,omitempty" yaml:"-" jsonschema:"create the database when its server does not have it"`
	Jobs           int    `json:"jobs,omitempty" yaml:"-" short:"j" jsonschema:"steps to load at once; 0 chooses"`
	OnError        string `json:"on_error,omitempty" yaml:"-" jsonschema:"after a step fails: stop (the default) or continue"`
	DryRun         bool   `json:"dry_run,omitempty" yaml:"-" short:"n" jsonschema:"verify the backup, plan it and say what would be done, and do nothing"`
}

// RestoreResult is what a restore did, or in a dry run would do.
type RestoreResult struct {
	// From is the backup's directory.
	From   string         `json:"from"`
	To     string         `json:"to"`
	Backup *BackupSummary `json:"backup"`
	Report
}

// Restore loads a backup, or part of one, into a database. Every file of
// the backup is checked before anything connects. Without AllowWrites only
// a dry run is allowed.
func (o *Ops) Restore(ctx context.Context, inv Invocation, req RestoreRequest) (*RestoreResult, error) {
	result, err := o.restore(ctx, inv, req)
	return result, wrap(OpRestore, err)
}

func (o *Ops) restore(ctx context.Context, inv Invocation, req RestoreRequest) (*RestoreResult, error) {
	if req.From == "" || req.To == "" {
		return nil, fmt.Errorf("%w: a restore needs from and to", errInvalid)
	}
	c, err := o.begin(inv)
	if err != nil {
		return nil, err
	}
	lib := siphon.RestoreRequest{Force: req.Force, CreateDatabase: req.CreateDatabase, Jobs: req.Jobs}
	if lib.Dir, err = c.backupDir(req.From); err != nil {
		return nil, fmt.Errorf("from: %w", err)
	}
	if lib.To, err = c.resolve(req.To, req.SSH, req.PasswordEnv); err != nil {
		return nil, fmt.Errorf("to: %w", err)
	}
	if lib.Selection, err = objects(req.Tables, req.Exclude, req.Include, req.Skip, req.Only); err != nil {
		return nil, err
	}
	if lib.ContinueOnError, err = continueOnError(req.OnError); err != nil {
		return nil, err
	}
	if !inv.AllowWrites && !req.DryRun {
		return nil, fmt.Errorf("%w: a restore writes to its destination; give dry_run to see the plan", ErrWritesNotAllowed)
	}
	client, err := c.client()
	if err != nil {
		return nil, err
	}
	job, err := client.PrepareRestore(ctx, lib)
	if err != nil {
		if errors.Is(err, siphon.ErrNotEmpty) {
			return nil, fmt.Errorf("%w (force goes ahead)", err)
		}
		return nil, err
	}
	defer func() { _ = job.Close() }()
	result := &RestoreResult{From: job.From, To: job.To, Backup: summary(job.From, job.Manifest), Report: Report{
		DryRun: req.DryRun, Jobs: job.Jobs, Plan: planned(job.Steps), Notices: notices(job.Notices),
		Pending: actions(job.Pending), Steps: []StepResult{},
	}}
	if req.DryRun {
		return result, nil
	}
	run, runErr := job.Run(ctx, inv.OnEvent)
	if run != nil {
		result.Steps, result.Bytes, result.Elapsed = outcomes(run.Steps), run.Bytes, Duration(run.Elapsed)
		result.Notices = notices(run.Notices)
	}
	return result, runErr
}

// Compressions are what a backup's compress takes.
func Compressions() []string {
	return []string{string(archive.Zstd), string(archive.Gzip), string(archive.None)}
}

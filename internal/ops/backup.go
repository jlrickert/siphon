package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
)

// BackupRequest backs up a database, or part of one, into a new directory.
type BackupRequest struct {
	From string `json:"from" jsonschema:"the database to back up: NAME, NAME:DATABASE or a URL"`
	Reach
	// Name names the backup in the backup directory. Empty names it by
	// backup_name_format.
	Name string `json:"name,omitempty" jsonschema:"the backup's name in the backup directory; by default <connection>-<database>-<date>-<time>, or as backup_name_format says"`
	// Dir is the directory to make for the backup instead of one in the
	// backup directory.
	Dir string `json:"dir,omitempty" flag:"to" jsonschema:"the directory to make for the backup, instead of one in the backup directory"`

	Selection

	Compress string `json:"compress,omitempty" jsonschema:"compression of the backup's files: zstd (the default), gzip or none"`
	// EncryptFor and NoEncrypt are instead of the configuration's keys.
	EncryptFor  []string `json:"encrypt_for,omitempty" jsonschema:"encrypt for these age public keys, or files of them, instead of the configuration's encrypt_for"`
	NoEncrypt   bool     `json:"no_encrypt,omitempty" jsonschema:"do not encrypt, whatever encrypt_for says"`
	KeepDefiner bool     `json:"keep_definer,omitempty" jsonschema:"keep each object's definer; a restore then needs the right to set it"`
	Snapshot    bool     `json:"snapshot,omitempty" jsonschema:"read the source in one transaction: no row filters, restored only whole"`
	Lock        bool     `json:"lock,omitempty" jsonschema:"lock each table while it is read"`
	Jobs        int      `json:"jobs,omitempty" short:"j" jsonschema:"steps to read at once; 0 chooses"`
	ChunkRows   int64    `json:"chunk_rows,omitempty" jsonschema:"split tables larger than this many rows; 0 is 100000, -1 never"`
	DryRun      bool     `json:"dry_run,omitempty" short:"n" jsonschema:"plan it and say what would be done, and do nothing"`
}

// BackupResult is what a backup did, or in a dry run would do.
type BackupResult struct {
	From string `json:"from"`
	Dir  string `json:"dir"`
	// Encrypted: the backup is encrypted, or in a dry run would be.
	Encrypted bool `json:"encrypted"`
	Report
	// Backup describes the finished backup; nil in a dry run or when it
	// failed.
	Backup *BackupSummary `json:"backup,omitempty"`
}

// What is the matter with a backup in a list.
const (
	// BackupLocked: it is encrypted, and no private key that fits was given.
	BackupLocked = "locked"
	// BackupDamaged: its manifest cannot be read.
	BackupDamaged = "damaged"
)

// BackupSummary is a backup as a list shows it.
type BackupSummary struct {
	// State is empty for a backup that can be read, and otherwise BackupLocked
	// or BackupDamaged. Problem then says why, and but for these, Name and Dir
	// nothing is known.
	State   string `json:"state,omitempty"`
	Problem string `json:"problem,omitempty"`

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

	Encrypted bool `json:"encrypted"`
}

func summary(dir string, m *archive.Manifest) *BackupSummary {
	return &BackupSummary{
		Name: m.Name, Dir: dir, CreatedAt: m.CreatedAt, Engine: m.Engine, Source: m.Source, Database: m.Database,
		Tables: len(m.Tables), Files: len(m.Units), Size: m.Size(), Bytes: m.Bytes(), Snapshot: m.Snapshot, Partial: m.Partial,
		Encrypted: m.Encrypted,
	}
}

// listed is a backup as a list found it.
func listed(e archive.Entry) BackupSummary {
	if e.Manifest != nil {
		return *summary(e.Dir, e.Manifest)
	}
	out := BackupSummary{Name: filepath.Base(e.Dir), Dir: e.Dir, State: BackupDamaged, Problem: e.Err.Error()}
	if errors.Is(e.Err, siphon.ErrNeedsKey) || errors.Is(e.Err, siphon.ErrWrongKey) {
		out.State, out.Encrypted = BackupLocked, true
	}
	return out
}

// Backup backs up a database into a new directory: in the backup directory by
// its name, or where Dir says.
func (o *Ops) Backup(ctx context.Context, req BackupRequest, onEvent func(engine.Event)) (_ *BackupResult, err error) {
	defer classify(OpBackup, &err)
	c, err := o.begin()
	if err != nil {
		return nil, err
	}
	lib, err := c.backupRequest(req)
	if err != nil {
		return nil, err
	}
	job, err := c.client.PrepareBackup(ctx, lib)
	if err != nil {
		return nil, err
	}
	defer func() { _ = job.Close() }()
	result := &BackupResult{From: job.From, Dir: job.Dir, Encrypted: len(lib.EncryptFor) > 0, Report: newReport(req.DryRun, job.Jobs, job.Steps, job.Notices, nil)}
	if req.DryRun {
		return result, nil
	}
	run, err := job.Run(ctx, onEvent)
	if run != nil {
		result.ran(run.Steps, run.Notices, run.Bytes, run.Elapsed)
		if run.Manifest != nil {
			result.Backup = summary(run.Dir, run.Manifest)
		}
	}
	return result, err
}

func (c *call) backupRequest(req BackupRequest) (lib siphon.BackupRequest, err error) {
	if req.From == "" {
		return lib, fmt.Errorf("%w: a backup needs from", errInvalid)
	}
	if lib.From, err = c.resolve(req.From, req.Reach); err != nil {
		return lib, fmt.Errorf("from: %w", err)
	}
	e, err := c.o.engine(lib.From.Kind)
	if err != nil {
		return lib, err
	}
	if lib.Compression, err = archive.ParseCompression(req.Compress); err != nil {
		return lib, fmt.Errorf("%w: compress: %w", errInvalid, err)
	}
	if lib.Read, err = readOf(req.Snapshot, req.Lock, req.ChunkRows, e.Caps()); err != nil {
		return lib, err
	}
	if lib.Selection, lib.Rows, err = c.selection(req.Selection); err != nil {
		return lib, err
	}
	if lib.EncryptFor, err = c.encryptFor(req.EncryptFor, req.NoEncrypt); err != nil {
		return lib, err
	}
	lib.KeepDefiner, lib.Jobs = req.KeepDefiner, req.Jobs
	switch {
	case req.Dir != "" && req.Name != "":
		err = fmt.Errorf("%w: dir is the backup's directory itself, and takes no name", errInvalid)
	case req.Dir != "":
		lib.Dir = c.o.path(req.Dir)
	case isPath(req.Name):
		err = fmt.Errorf("%w: name %q: a backup's name is not a path (dir takes one)", errInvalid, req.Name)
	case req.Name != "":
		lib.Dir = filepath.Join(c.backups, req.Name)
	default:
		lib.Dir, err = c.newBackupDir("", lib.From)
	}
	return lib, err
}

// BackupListRequest lists the backups in a directory.
type BackupListRequest struct {
	Dir string `json:"dir,omitempty" flag:"-" jsonschema:"the directory to list; empty is the backup directory"`
	Unlock
}

// BackupListResult is the finished backups in a directory, newest first, and
// after them those that cannot be read.
type BackupListResult struct {
	Dir     string          `json:"dir"`
	Backups []BackupSummary `json:"backups"`
}

// BackupList lists the finished backups directly inside a directory: the
// backup directory, which may not exist before the first backup, or one named,
// which must.
func (o *Ops) BackupList(ctx context.Context, req BackupListRequest) (_ *BackupListResult, err error) {
	defer classify(OpBackupList, &err)
	c, err := o.beginReading(req.Unlock)
	if err != nil {
		return nil, err
	}
	dir := c.backups
	if req.Dir != "" {
		dir = o.path(req.Dir)
		if _, err := o.rt.Stat(dir, true); err != nil {
			return nil, err
		}
	}
	entries, err := c.client.ListBackups(ctx, dir)
	if err != nil {
		return nil, err
	}
	result := &BackupListResult{Dir: dir, Backups: []BackupSummary{}}
	for _, entry := range entries {
		result.Backups = append(result.Backups, listed(entry))
	}
	return result, nil
}

// BackupVerifyRequest checks a backup's files against its manifest.
type BackupVerifyRequest struct {
	Backup string `json:"backup" flag:"-" jsonschema:"the backup: its name in the backup directory, or its directory (a path with a /)"`
	Unlock
}

// BackupVerifyResult is a backup that was checked and is whole.
type BackupVerifyResult struct {
	BackupSummary
}

// BackupVerify checks every file of a backup against the size and checksum its
// manifest records.
func (o *Ops) BackupVerify(ctx context.Context, req BackupVerifyRequest) (_ *BackupVerifyResult, err error) {
	defer classify(OpBackupVerify, &err)
	c, err := o.beginReading(req.Unlock)
	if err != nil {
		return nil, err
	}
	dir, err := c.backupDir(req.Backup)
	if err != nil {
		return nil, err
	}
	m, err := c.client.VerifyBackup(ctx, dir)
	if err != nil {
		return nil, withKeyHint(err)
	}
	return &BackupVerifyResult{*summary(dir, m)}, nil
}

// BackupExtractRequest writes a backup's SQL out.
type BackupExtractRequest struct {
	Backup string `json:"backup" flag:"-" jsonschema:"the backup: its name in the backup directory, or its directory (a path with a /)"`
	Unlock
	// Output is a file to write; empty writes to the writer given.
	Output string `json:"output,omitempty" short:"o" jsonschema:"the file to write; empty writes to standard output"`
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
func (o *Ops) BackupExtract(ctx context.Context, req BackupExtractRequest, w io.Writer) (_ *BackupExtractResult, err error) {
	defer classify(OpBackupExtract, &err)
	c, err := o.beginReading(req.Unlock)
	if err != nil {
		return nil, err
	}
	dir, err := c.backupDir(req.Backup)
	if err != nil {
		return nil, err
	}
	result := &BackupExtractResult{Dir: dir, Output: req.Output}
	if req.Output == "" {
		result.Bytes, err = c.client.ExtractBackup(ctx, dir, w)
		return result, withKeyHint(err)
	}
	result.Bytes, err = c.extractInto(ctx, dir, o.path(req.Output))
	return result, withKeyHint(err)
}

// extractInto writes the SQL of the backup in dir to the file at path. What the
// file held is replaced only once the SQL is whole.
func (c *call) extractInto(ctx context.Context, dir, path string) (int64, error) {
	rt := c.o.rt
	partial := path + ".partial"
	if info, err := rt.Stat(path, true); err == nil && !info.Mode().IsRegular() {
		// A device or a pipe is written to, not replaced.
		partial = path
	}
	file, err := rt.OpenFile(partial, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := c.client.ExtractBackup(ctx, dir, file)
	err = errors.Join(err, file.Close())
	switch {
	case partial == path:
	case err != nil:
		_ = rt.Remove(partial, false)
	default:
		err = rt.Rename(partial, path)
	}
	return n, err
}

// Compressions are what a backup's compress takes.
func Compressions() []string {
	return []string{string(archive.Zstd), string(archive.Gzip), string(archive.None)}
}

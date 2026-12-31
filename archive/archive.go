// Package archive is the on-disk form of a backup: a directory holding one
// compressed file per step of the plan that read the source
// (units/NNNN-phase-name.sql.zst), and manifest.json, which lists them in
// the order they are restored, with the size and SHA-256 of each file as
// stored, what each covers, and where the backup was taken from.
//
// The manifest is written last, so a directory without one is a backup
// that did not finish, and is not a backup.
//
// A unit file can be larger than memory, and the runtime reads a file only
// whole, so unit files are read as streams: through the runtime's file system
// if it is an Opener, and otherwise through rt.HostPath and the os package,
// an exception to the rule that all I/O goes through the runtime. Everything
// else (the manifest, making directories, writing units) goes through it.
// So a caller whose file system changes what it writes, by encrypting it say,
// makes it an Opener too.
//
// Things to keep true:
//
//   - The manifest is written last, whole. A directory without one is not a
//     backup (ErrNotBackup), and List leaves it out.
//   - A backup is written only into a directory that does not exist
//     (ErrExists), made without parents so two runs cannot share one. It is
//     0700 and its files 0600.
//   - What a manifest says is data. A unit file that is not inside units/, is
//     named twice or covers an unknown kind is refused, and so is one that
//     leads out of the backup through a link or is not a regular file.
//   - A format other than FormatVersion is refused, not read. Backups of
//     format 2 exist: what it says on disk does not change.
package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/pool"
)

const (
	// ManifestName is the manifest's file name inside a backup directory.
	ManifestName = "manifest.json"
	// FormatVersion is the manifest format this package writes and reads.
	// Format 1 was an earlier build's, with stages instead of coverage, and
	// is refused.
	FormatVersion = 2

	// UnitsDir is the directory of a backup that holds its unit files.
	UnitsDir = "units"
)

var (
	// ErrNotBackup: a directory holds no finished backup.
	ErrNotBackup = errors.New("not a backup")
	// ErrCorrupt: a backup's files do not match its manifest, or the
	// manifest says something impossible.
	ErrCorrupt = errors.New("backup is corrupt")
	// ErrExists: a backup is written only into a directory that does not
	// exist yet.
	ErrExists = errors.New("the backup directory already exists")
)

// Manifest describes a backup.
type Manifest struct {
	Format    int       `json:"format"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`

	// Engine is the source's engine, and ServerVersion its server's version
	// as it reported it.
	Engine        engine.Kind `json:"engine"`
	ServerVersion string      `json:"server_version"`
	// Source names the target the backup was taken from (Target.Label),
	// and Database its database: a name on a server, a path for a file.
	Source   string `json:"source"`
	Database string `json:"database,omitempty"`

	Compression Compression `json:"compression"`
	// Snapshot: the backup is one consistent read of the source, in one
	// unit. Otherwise each table was read at its own moment.
	Snapshot bool `json:"snapshot"`
	// KeepDefiner: definers and owners were kept as they were. Otherwise
	// they were stripped when the backup was taken.
	KeepDefiner bool `json:"keep_definer,omitempty"`
	// Partial: the backup does not hold the whole database, as objects were
	// left out or rows filtered.
	Partial bool `json:"partial"`
	// Tables are the tables in the backup. Filters says, by each table's
	// Object.String, how the rows of those not taken whole were narrowed.
	Tables  []engine.Object   `json:"tables"`
	Filters map[string]Filter `json:"filters,omitempty"`
	// Parents are, by each table's Object.String, the tables it is a
	// partition or a child of (engine.Table.Parents), whether or not the
	// backup holds them. A backup of triggers without their tables has
	// those of the tables the triggers are on.
	Parents map[string][]engine.Object `json:"parents,omitempty"`

	// Units are the backup's files, in the order they are restored.
	Units []Unit `json:"units"`
}

// Filter records how a table's rows were narrowed (engine.RowFilter).
type Filter struct {
	Where      string     `json:"where,omitempty"`
	TimeColumn string     `json:"time_column,omitempty"`
	Since      *time.Time `json:"since,omitempty"`
	Until      *time.Time `json:"until,omitempty"`
	Limit      int        `json:"limit,omitempty"`
}

// FilterOf records f.
func FilterOf(f engine.RowFilter) Filter {
	out := Filter{Where: f.Where, TimeColumn: f.TimeColumn, Limit: f.Limit}
	if !f.Since.IsZero() {
		since := f.Since.UTC()
		out.Since = &since
	}
	if !f.Until.IsZero() {
		until := f.Until.UTC()
		out.Until = &until
	}
	return out
}

// Unit is one file of a backup: the output of one step of the plan that
// read the source.
type Unit struct {
	// Phase, Covers and Chunk are the step's (engine.Step).
	Phase  engine.Phase
	Covers engine.Coverage
	Chunk  int
	// Parallel: the step could run beside its neighbours of the same phase,
	// so the unit can be restored beside them.
	Parallel bool
	// Cleanup is what a restore sends to the load when the unit did not
	// finish loading (engine.Step.Cleanup).
	Cleanup string

	// File is the unit's file, relative to the backup directory.
	File string
	// Bytes is the size of the content, Size the size of the file.
	Bytes int64
	Size  int64
	// SHA256 is the checksum of the file as stored.
	SHA256 string
}

// unitJSON is how a Unit is written in a manifest.
type unitJSON struct {
	Phase    engine.Phase `json:"phase"`
	Covers   coverageJSON `json:"covers"`
	Chunk    int          `json:"chunk,omitempty"`
	Parallel bool         `json:"parallel,omitempty"`
	Cleanup  string       `json:"cleanup,omitempty"`
	File     string       `json:"file"`
	Bytes    int64        `json:"bytes"`
	Size     int64        `json:"size"`
	SHA256   string       `json:"sha256"`
}

// coverageJSON has the table as its Object.String, which does not say where
// a schema ends and a name begins. ReadManifest finds that out.
type coverageJSON struct {
	Kind  engine.CoverKind `json:"kind"`
	Table string           `json:"table,omitempty"`
}

// MarshalJSON writes the unit as a manifest holds it.
func (u Unit) MarshalJSON() ([]byte, error) {
	return json.Marshal(unitJSON{
		Phase: u.Phase, Covers: coverageJSON{Kind: u.Covers.Kind, Table: u.Covers.Table.String()}, Chunk: u.Chunk,
		Parallel: u.Parallel, Cleanup: u.Cleanup, File: u.File, Bytes: u.Bytes, Size: u.Size, SHA256: u.SHA256,
	})
}

// UnmarshalJSON reads the unit as a manifest holds it. The table it covers is
// all in its Name until ReadManifest has looked it up.
func (u *Unit) UnmarshalJSON(data []byte) error {
	var w unitJSON
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*u = Unit{
		Phase: w.Phase, Covers: engine.Coverage{Kind: w.Covers.Kind, Table: engine.Object{Name: w.Covers.Table}}, Chunk: w.Chunk,
		Parallel: w.Parallel, Cleanup: w.Cleanup, File: w.File, Bytes: w.Bytes, Size: w.Size, SHA256: w.SHA256,
	}
	return nil
}

// Name names the unit in messages, as engine.StepName names its step.
func (u Unit) Name() string {
	return engine.StepName(u.Phase, u.Covers, u.Chunk)
}

// Size returns the total size of the backup's unit files.
func (m *Manifest) Size() int64 {
	var total int64
	for _, unit := range m.Units {
		total += unit.Size
	}
	return total
}

// Bytes returns the total size of the backup's content, uncompressed.
func (m *Manifest) Bytes() int64 {
	var total int64
	for _, unit := range m.Units {
		total += unit.Bytes
	}
	return total
}

// WholeOnly reports whether the backup can only be restored whole: the rows
// of its tables are together in one unit, as a snapshot's are. Definitions
// that are together (engine.CoverAll) are for the engine to take apart.
func (m *Manifest) WholeOnly() bool {
	for _, unit := range m.Units {
		if unit.Covers.Kind == engine.CoverAll && m.Snapshot {
			return true
		}
	}
	return false
}

// Create makes the directory of a new backup, and its directory of units.
// The directory must not exist (ErrExists); its parents are made as
// needed. Only the current user can enter it.
func Create(rt *toolkit.Runtime, dir string) error {
	if dir == "" {
		return errors.New("a backup needs a directory")
	}
	if _, err := rt.Stat(dir, false); err == nil {
		return fmt.Errorf("%w: %s", ErrExists, dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if parent := filepath.Dir(dir); parent != "" {
		if err := rt.Mkdir(parent, 0o755, true); err != nil {
			return fmt.Errorf("creating %s: %w", parent, err)
		}
	}
	// Not with parents: two backups into one directory must not both
	// succeed.
	if err := rt.Mkdir(dir, 0o700, false); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%w: %s", ErrExists, dir)
		}
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	if err := rt.Chmod(dir, 0o700); err != nil {
		return err
	}
	if err := rt.Mkdir(filepath.Join(dir, UnitsDir), 0o700, false); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Join(dir, UnitsDir), err)
	}
	return nil
}

// WriteManifest writes the manifest into dir, which marks the backup
// finished. It is written whole or not at all.
func WriteManifest(rt *toolkit.Runtime, dir string, m *Manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return rt.AtomicWriteFile(filepath.Join(dir, ManifestName), append(data, '\n'), 0o600)
}

// ReadManifest reads the manifest of the backup in dir, and checks it: its
// format, its compression, and that every unit file it names is inside the
// backup's directory of units, named once, and covers a kind there is.
func ReadManifest(rt *toolkit.Runtime, dir string) (*Manifest, error) {
	data, err := rt.ReadFile(filepath.Join(dir, ManifestName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s: %w (it has no %s)", dir, ErrNotBackup, ManifestName)
		}
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: %w: reading the manifest: %w", dir, ErrCorrupt, err)
	}
	if m.Format != FormatVersion {
		return nil, fmt.Errorf("%s: backup format %d is not supported (this version reads format %d)", dir, m.Format, FormatVersion)
	}
	if err := m.check(); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", dir, ErrCorrupt, err)
	}
	m.resolveTables()
	return &m, nil
}

// resolveTables makes the table each unit covers the Object it is, out of
// the text the manifest has: one of the manifest's tables, or, for triggers
// backed up without their table, what comes before the first point is its
// schema.
func (m *Manifest) resolveTables() {
	byName := map[string]engine.Object{}
	for _, table := range m.Tables {
		byName[table.String()] = table
	}
	for i := range m.Units {
		covered := &m.Units[i].Covers.Table
		if table, ok := byName[covered.Name]; ok {
			*covered = table
		} else if schema, name, ok := strings.Cut(covered.Name, "."); ok {
			*covered = engine.Object{Schema: schema, Name: name}
		}
	}
}

// check refuses a manifest that says something impossible. The manifest is
// data from disk: it is never followed out of the backup.
func (m *Manifest) check() error {
	if !m.Compression.valid() {
		return fmt.Errorf("unknown compression %q", m.Compression)
	}
	if m.Engine == "" {
		return errors.New("it names no engine")
	}
	seen := map[string]bool{}
	for _, unit := range m.Units {
		if !unitPath(unit.File) {
			return fmt.Errorf("unit file %q is not in the backup's %s directory", unit.File, UnitsDir)
		}
		if seen[filepath.Clean(unit.File)] {
			return fmt.Errorf("unit file %q is named twice", unit.File)
		}
		seen[filepath.Clean(unit.File)] = true
		switch unit.Covers.Kind {
		case engine.CoverTable, engine.CoverTriggers, engine.CoverViews, engine.CoverRoutines, engine.CoverEvents, engine.CoverAll:
		default:
			return fmt.Errorf("unit %s covers %q, which is no kind of object", unit.File, unit.Covers.Kind)
		}
		if unit.Size < 0 || unit.Bytes < 0 {
			return fmt.Errorf("unit %s has a negative size", unit.File)
		}
	}
	return nil
}

// unitPath reports whether file is a path inside the units directory, as
// written: relative, with nothing that climbs out.
func unitPath(file string) bool {
	if file == "" || !filepath.IsLocal(file) {
		return false
	}
	dir, name := filepath.Split(filepath.Clean(file))
	return filepath.Clean(dir) == UnitsDir && name != ""
}

var unsafeFileChars = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// safeName replaces whatever in a name does not belong in one element of a
// path, on any platform, with an underscore, and cuts it to limit bytes.
func safeName(name string, limit int) string {
	safe := strings.Trim(unsafeFileChars.ReplaceAllString(name, "_"), ".")
	if len(safe) > limit {
		safe = safe[:limit]
	}
	return safe
}

// unitFile names the file of the index-th unit. The index keeps names
// unique whatever the unit covers; the rest is for people looking at the
// directory.
func unitFile(index int, unit Unit, compression Compression) string {
	name := fmt.Sprintf("%04d-%s", index+1, safeName(string(unit.Phase), 40))
	if !unit.Covers.Table.IsZero() {
		name += "-" + safeName(unit.Covers.Table.String(), 80)
	}
	if unit.Chunk > 0 {
		name += fmt.Sprintf("-%03d", unit.Chunk)
	}
	return filepath.Join(UnitsDir, name+".sql"+compression.Extension())
}

// UnitWriter writes one unit's file. Write the content to it, Close it,
// then take its Entry for the manifest.
type UnitWriter struct {
	entry      Unit
	file       io.WriteCloser
	stored     *countingWriter
	compressor io.WriteCloser
	sum        hash.Hash
	closed     bool
}

// CreateUnit creates the file of the index-th unit of the backup in dir,
// which Create made. unit's Phase, Covers, Chunk, Parallel and Cleanup are
// kept; the writer fills in the rest. A file that is there already is not
// overwritten.
func CreateUnit(rt *toolkit.Runtime, dir string, index int, unit Unit, compression Compression) (*UnitWriter, error) {
	unit.File = unitFile(index, unit, compression)
	unit.Bytes, unit.Size, unit.SHA256 = 0, 0, ""
	w := &UnitWriter{entry: unit, sum: sha256.New()}
	file, err := rt.OpenFile(filepath.Join(dir, unit.File), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	w.file = file
	w.stored = &countingWriter{w: io.MultiWriter(file, w.sum)}
	if w.compressor, err = compression.Writer(w.stored); err != nil {
		_ = file.Close()
		return nil, err
	}
	return w, nil
}

// Write compresses p into the unit's file.
func (w *UnitWriter) Write(p []byte) (int, error) {
	n, err := w.compressor.Write(p)
	w.entry.Bytes += int64(n)
	return n, err
}

// Close finishes the file. Closing again does nothing.
func (w *UnitWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	err := errors.Join(w.compressor.Close(), w.file.Close())
	w.entry.Size = w.stored.n
	w.entry.SHA256 = hex.EncodeToString(w.sum.Sum(nil))
	return err
}

// Entry returns the unit's manifest entry. It is complete after Close.
func (w *UnitWriter) Entry() Unit { return w.entry }

// Opener is a runtime's file system that can also read a file as a stream.
// Unit files are read through it where there is one.
type Opener interface {
	// Open opens the file at path, which is absolute, on the host, and leads
	// through no link.
	Open(path string) (io.ReadCloser, error)
}

// openFile opens a unit file of the backup in dir for reading, refusing one
// that is not a regular file inside the backup's directory once links are
// followed.
//
// The runtime can only read a file whole, and a unit may be larger than
// memory, so this opens the file's host path: with the runtime's file system
// if that is an Opener, and otherwise with the os package.
func openFile(rt *toolkit.Runtime, dir, file string) (io.ReadCloser, error) {
	if !unitPath(file) {
		return nil, fmt.Errorf("%w: unit file %q is not in the backup's %s directory", ErrCorrupt, file, UnitsDir)
	}
	hostDir, err := rt.HostPath(dir)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(hostDir, file)
	realDir, err := filepath.EvalSymlinks(hostDir)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(realDir, real); err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("%w: unit file %s leads out of the backup", ErrCorrupt, file)
	}
	// Looked at before it is opened: opening a pipe waits for a writer.
	info, err := os.Stat(real)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: unit file %s is not a regular file", ErrCorrupt, file)
	}
	if fsys, ok := rt.FS().(Opener); ok {
		return fsys.Open(real)
	}
	return os.Open(real)
}

// OpenUnit opens a unit's content, decompressed.
func OpenUnit(rt *toolkit.Runtime, dir string, m *Manifest, unit Unit) (io.ReadCloser, error) {
	file, err := openFile(rt, dir, unit.File)
	if err != nil {
		return nil, err
	}
	reader, err := m.Compression.Reader(file)
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("%s: %w", unit.File, err)
	}
	return &unitReader{Reader: reader, close: func() error { return errors.Join(reader.Close(), file.Close()) }}, nil
}

type unitReader struct {
	io.Reader
	close func() error
}

func (r *unitReader) Close() error { return r.close() }

// Verify checks every unit file of the backup in dir against the manifest:
// that it is there, of the recorded size, and has the recorded checksum.
// The error wraps ErrCorrupt and names every file that fails. Files are
// read several at a time.
func Verify(ctx context.Context, rt *toolkit.Runtime, dir string, m *Manifest) error {
	problems := make([]error, len(m.Units))
	indexes := make([]int, len(m.Units))
	for i := range indexes {
		indexes[i] = i
	}
	pool.Run(ctx, runtime.GOMAXPROCS(0), indexes, false, func(ctx context.Context, i int) error {
		if err := verifyUnit(ctx, rt, dir, m.Units[i]); err != nil {
			problems[i] = fmt.Errorf("%s: %w", m.Units[i].File, err)
		}
		return nil
	}, nil)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := errors.Join(problems...); err != nil {
		return fmt.Errorf("%s: %w: %w", dir, ErrCorrupt, err)
	}
	return nil
}

func verifyUnit(ctx context.Context, rt *toolkit.Runtime, dir string, unit Unit) error {
	file, err := openFile(rt, dir, unit.File)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return errors.New("missing")
		}
		return err
	}
	defer func() { _ = file.Close() }()
	sum := sha256.New()
	size, err := io.Copy(sum, contextReader{ctx, file})
	if err != nil {
		return err
	}
	if size != unit.Size {
		return fmt.Errorf("is %d bytes, the manifest says %d", size, unit.Size)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != unit.SHA256 {
		return errors.New("checksum does not match")
	}
	return nil
}

// Extract writes the content of the backup's units to w, decompressed, in
// the order a restore loads them, and returns how many bytes it wrote. It
// does not verify the backup first; Verify does.
func Extract(ctx context.Context, rt *toolkit.Runtime, dir string, m *Manifest, w io.Writer) (int64, error) {
	var written int64
	for _, unit := range m.Units {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		reader, err := OpenUnit(rt, dir, m, unit)
		if err != nil {
			return written, err
		}
		n, err := io.Copy(w, contextReader{ctx, reader})
		written += n
		if err = errors.Join(err, reader.Close()); err != nil {
			return written, fmt.Errorf("%s: %w", unit.File, err)
		}
	}
	return written, nil
}

// Entry is a backup found in a directory of backups.
type Entry struct {
	// Dir is the backup's directory.
	Dir      string    `json:"dir"`
	Manifest *Manifest `json:"manifest"`
}

// List returns the finished backups directly inside root, newest first. A
// directory that does not exist yet holds none. What is not a finished
// backup (no manifest, one that cannot be read, a stray file) is left out.
func List(rt *toolkit.Runtime, root string) ([]Entry, error) {
	children, err := rt.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	entries := []Entry{}
	for _, child := range children {
		if !child.IsDir() {
			continue
		}
		dir := filepath.Join(root, child.Name())
		manifest, err := ReadManifest(rt, dir)
		if err != nil {
			continue
		}
		entries = append(entries, Entry{Dir: dir, Manifest: manifest})
	}
	slices.SortStableFunc(entries, func(a, b Entry) int {
		if c := b.Manifest.CreatedAt.Compare(a.Manifest.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.Dir, b.Dir)
	})
	return entries, nil
}

// contextReader is a reader that ends with its context, for files too large
// to finish first.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

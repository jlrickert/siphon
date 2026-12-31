package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

var units = []struct {
	unit    Unit
	content string
}{
	{Unit{Phase: "schema", Covers: engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "orders"}}}, "CREATE TABLE orders;\n"},
	{Unit{Phase: "data", Covers: engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "odd name/with:chars"}}, Chunk: 2, Parallel: true}, "INSERT INTO x VALUES (1);\n"},
	{Unit{Phase: "views", Covers: engine.Coverage{Kind: engine.CoverViews}, Cleanup: "DROP VIEW v;"}, ""},
}

// writeBackup writes a small backup and returns its manifest.
func writeBackup(t *testing.T, rt *toolkit.Runtime, dir string, compression Compression, created time.Time) *Manifest {
	t.Helper()
	require.NoError(t, Create(rt, dir))
	m := &Manifest{
		Format: FormatVersion, Name: filepath.Base(dir), CreatedAt: created,
		Engine: engine.MariaDB, ServerVersion: "11.8.2-MariaDB", Source: "dev", Database: "shop",
		Compression: compression, Tables: []engine.Object{{Name: "orders"}},
	}
	for i, unit := range units {
		w, err := CreateUnit(rt, dir, i, unit.unit, compression)
		require.NoError(t, err)
		_, err = io.WriteString(w, unit.content)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		require.NoError(t, w.Close(), "closing again does nothing")
		m.Units = append(m.Units, w.Entry())
	}
	require.NoError(t, WriteManifest(rt, dir, m))
	return m
}

func TestRoundTrip(t *testing.T) {
	t.Parallel()
	for _, compression := range []Compression{Zstd, Gzip, None} {
		t.Run(string(compression), func(t *testing.T) {
			t.Parallel()
			sb := sandbox.NewSandbox(t, nil)
			rt := sb.Runtime()
			written := writeBackup(t, rt, "repo/one", compression, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))

			m, err := ReadManifest(rt, "repo/one")
			require.NoError(t, err)
			require.Equal(t, written, m)
			require.NoError(t, Verify(context.Background(), rt, "repo/one", m))

			ext := map[Compression]string{Zstd: ".sql.zst", Gzip: ".sql.gz", None: ".sql"}[compression]
			require.Equal(t, filepath.Join("units", "0001-schema-orders"+ext), m.Units[0].File)
			require.Equal(t, filepath.Join("units", "0002-data-odd_name_with_chars-002"+ext), m.Units[1].File)
			require.Equal(t, filepath.Join("units", "0003-views"+ext), m.Units[2].File)
			require.EqualValues(t, len("CREATE TABLE orders;\n"), m.Units[0].Bytes)
			require.Len(t, m.Units[0].SHA256, 64)
			require.EqualValues(t, 47, m.Bytes())
			require.Positive(t, m.Size())
			require.Equal(t, engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "odd name/with:chars"}}, m.Units[1].Covers)
			require.True(t, m.Units[1].Parallel)
			require.Equal(t, "DROP VIEW v;", m.Units[2].Cleanup)
			require.False(t, m.WholeOnly())

			reader, err := OpenUnit(rt, "repo/one", m, m.Units[1])
			require.NoError(t, err)
			content, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.NoError(t, reader.Close())
			require.Equal(t, "INSERT INTO x VALUES (1);\n", string(content))

			var out bytes.Buffer
			n, err := Extract(context.Background(), rt, "repo/one", m, &out)
			require.NoError(t, err)
			require.EqualValues(t, 47, n)
			require.Equal(t, "CREATE TABLE orders;\nINSERT INTO x VALUES (1);\n", out.String())
		})
	}
}

// The manifest is written in a form of its own, with names for people.
func TestManifestForm(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	writeBackup(t, rt, "b", Zstd, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	data, err := rt.ReadFile("b/manifest.json")
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal(data, &raw))
	require.EqualValues(t, FormatVersion, raw["format"])
	unit := raw["units"].([]any)[1].(map[string]any)
	require.Equal(t, map[string]any{"kind": "table", "table": "odd name/with:chars"}, unit["covers"])
	require.EqualValues(t, 2, unit["chunk"])
	require.Equal(t, []any{map[string]any{"name": "orders"}}, raw["tables"])

	info, err := rt.Stat("b/manifest.json", false)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	info, err = rt.Stat("b", false)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

// maskedFS keeps files in another form than they are written and read in, as
// one that encrypts them does.
type maskedFS struct {
	toolkit.FileSystem
	opened atomic.Int32
}

func mask(p []byte) []byte {
	out := make([]byte, len(p))
	for i, b := range p {
		out[i] = b ^ 0x5a
	}
	return out
}

type maskedReader struct{ io.ReadCloser }

func (r maskedReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	copy(p, mask(p[:n]))
	return n, err
}

type maskedWriter struct{ io.WriteCloser }

func (w maskedWriter) Write(p []byte) (int, error) { return w.WriteCloser.Write(mask(p)) }

func (f *maskedFS) Open(path string) (io.ReadCloser, error) {
	f.opened.Add(1)
	file, err := os.Open(path)
	return maskedReader{file}, err
}

func (f *maskedFS) OpenFile(path string, flag int, perm os.FileMode) (io.WriteCloser, error) {
	w, err := f.FileSystem.OpenFile(path, flag, perm)
	return maskedWriter{w}, err
}

func (f *maskedFS) ReadFile(path string) ([]byte, error) {
	data, err := f.FileSystem.ReadFile(path)
	return mask(data), err
}

func (f *maskedFS) AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	return f.FileSystem.AtomicWriteFile(path, mask(data), perm)
}

// A file system that is an Opener is what every file is written and read
// through, and the same is refused.
func TestOpener(t *testing.T) {
	t.Parallel()
	for _, compression := range []Compression{Zstd, Gzip, None} {
		t.Run(string(compression), func(t *testing.T) {
			t.Parallel()
			fsys := &maskedFS{FileSystem: sandbox.NewSandbox(t, nil).Runtime().FS()}
			rt, err := toolkit.NewTestRuntime(fsys.GetJail(), "/home/testuser", "testuser", toolkit.WithRuntimeFileSystem(fsys))
			require.NoError(t, err)
			writeBackup(t, rt, "b", compression, time.Now())

			// On the disk they are in the other form.
			host, err := rt.HostPath("b")
			require.NoError(t, err)
			stored, err := os.ReadFile(filepath.Join(host, ManifestName))
			require.NoError(t, err)
			require.False(t, json.Valid(stored))
			require.True(t, json.Valid(mask(stored)))

			m, err := ReadManifest(rt, "b")
			require.NoError(t, err)
			require.NoError(t, Verify(t.Context(), rt, "b", m))
			var out bytes.Buffer
			_, err = Extract(t.Context(), rt, "b", m, &out)
			require.NoError(t, err)
			require.Equal(t, units[0].content+units[1].content+units[2].content, out.String())
			require.EqualValues(t, 2*len(units), fsys.opened.Load())

			file := filepath.Join(host, m.Units[0].File)
			stored, err = os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, m.Units[0].SHA256, fmt.Sprintf("%x", sha256.Sum256(mask(stored))))
			stored[len(stored)-1] ^= 0xff
			require.NoError(t, os.WriteFile(file, stored, 0o600))
			require.ErrorContains(t, Verify(t.Context(), rt, "b", m), m.Units[0].File+": checksum does not match")

			elsewhere := filepath.Join(filepath.Dir(host), "elsewhere")
			require.NoError(t, os.Rename(file, elsewhere))
			require.NoError(t, os.Symlink(elsewhere, file))
			opened := fsys.opened.Load()
			_, err = OpenUnit(rt, "b", m, m.Units[0])
			require.ErrorContains(t, err, "leads out of the backup")
			require.Equal(t, opened, fsys.opened.Load(), "it is not opened")
		})
	}
}

func TestVerifyFindsDamage(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	m := writeBackup(t, rt, "b", Zstd, time.Now())

	// Same size, different content.
	file := filepath.Join("b", m.Units[0].File)
	data, err := rt.ReadFile(file)
	require.NoError(t, err)
	data[len(data)-1] ^= 0xff
	require.NoError(t, rt.WriteFile(file, data, 0o600))
	require.NoError(t, rt.AppendFile(filepath.Join("b", m.Units[1].File), []byte("x"), 0o600))
	require.NoError(t, rt.Remove(filepath.Join("b", m.Units[2].File), false))

	err = Verify(context.Background(), rt, "b", m)
	require.ErrorIs(t, err, ErrCorrupt)
	require.ErrorContains(t, err, m.Units[0].File+": checksum does not match")
	require.ErrorContains(t, err, m.Units[1].File+": is ")
	require.ErrorContains(t, err, m.Units[2].File+": missing")
}

func TestVerifyRefusesLinksOut(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	m := writeBackup(t, rt, "b", None, time.Now())
	require.NoError(t, rt.WriteFile("elsewhere.sql", []byte("CREATE TABLE orders;\n"), 0o600))
	file := filepath.Join("b", m.Units[0].File)
	require.NoError(t, rt.Remove(file, false))
	require.NoError(t, rt.Symlink("elsewhere.sql", file))

	err := Verify(context.Background(), rt, "b", m)
	require.ErrorIs(t, err, ErrCorrupt)
	require.ErrorContains(t, err, "leads out of the backup")
	_, err = OpenUnit(rt, "b", m, m.Units[0])
	require.ErrorIs(t, err, ErrCorrupt)
}

// Opening a pipe would wait for someone to write into it.
func TestVerifyRefusesAPipe(t *testing.T) {
	t.Parallel()
	rt := sandbox.NewSandbox(t, nil).Runtime()
	m := writeBackup(t, rt, "b", None, time.Now())
	host, err := rt.HostPath(filepath.Join("b", m.Units[0].File))
	require.NoError(t, err)
	require.NoError(t, os.Remove(host))
	require.NoError(t, syscall.Mkfifo(host, 0o600))
	require.ErrorIs(t, Verify(context.Background(), rt, "b", m), ErrCorrupt)
}

func TestReadManifestRefusals(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()

	_, err := ReadManifest(rt, "nowhere")
	require.ErrorIs(t, err, ErrNotBackup)

	write := func(dir, manifest string) error {
		require.NoError(t, rt.WriteFile(dir+"/manifest.json", []byte(manifest), 0o600))
		_, err := ReadManifest(rt, dir)
		return err
	}
	require.ErrorContains(t, write("future", `{"format": 99}`), "backup format 99 is not supported")
	require.ErrorContains(t, write("old", `{"format": 1}`), "backup format 1 is not supported")
	require.ErrorIs(t, write("junk", `{`), ErrCorrupt)

	unit := func(file, kind string) string {
		return `{"format": 2, "engine": "mariadb", "compression": "zstd", "units": [{"file": "` + file + `", "covers": {"kind": "` + kind + `"}}]}`
	}
	for _, file := range []string{"../../etc/passwd", "/etc/passwd", "units/../../x", "elsewhere/0001.sql", "manifest.json", "units", ""} {
		err := write("escape", unit(file, "table"))
		require.ErrorIs(t, err, ErrCorrupt, file)
	}
	require.NoError(t, write("fine", unit("units/0001-data.sql.zst", "table")))
	require.ErrorContains(t, write("kind", unit("units/0001.sql", "planets")), `covers "planets"`)
	require.ErrorContains(t, write("twice", `{"format": 2, "engine": "mariadb", "compression": "zstd", "units": [
		{"file": "units/a.sql", "covers": {"kind": "table"}}, {"file": "units/./a.sql", "covers": {"kind": "table"}}]}`), "named twice")
	require.ErrorContains(t, write("compression", `{"format": 2, "engine": "mariadb", "compression": "xz"}`), `unknown compression "xz"`)
	require.ErrorContains(t, write("engine", `{"format": 2, "compression": "none"}`), "names no engine")
}

func TestCreate(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	require.NoError(t, Create(rt, "deep/down/b"))
	require.ErrorIs(t, Create(rt, "deep/down/b"), ErrExists)
	require.NoError(t, rt.WriteFile("file", []byte("x"), 0o600))
	require.ErrorIs(t, Create(rt, "file"), ErrExists)
	require.Error(t, Create(rt, ""))

	unit := Unit{Phase: "data", Covers: engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "orders"}}}
	w, err := CreateUnit(rt, "deep/down/b", 0, unit, None)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	_, err = CreateUnit(rt, "deep/down/b", 0, unit, None)
	require.ErrorIs(t, err, fs.ErrExist, "a unit file is never overwritten")
}

func TestList(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()

	entries, err := List(rt, "repo")
	require.NoError(t, err)
	require.Empty(t, entries)

	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeBackup(t, rt, "repo/old", Zstd, day)
	writeBackup(t, rt, "repo/new", Zstd, day.AddDate(0, 0, 2))
	writeBackup(t, rt, "repo/mid", Zstd, day.AddDate(0, 0, 1))
	// An unfinished backup and a stray file are not backups.
	require.NoError(t, Create(rt, "repo/unfinished"))
	w, err := CreateUnit(rt, "repo/unfinished", 0, Unit{Phase: "data", Covers: engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "x"}}}, Zstd)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, rt.WriteFile("repo/notes.txt", []byte("hi"), 0o600))

	entries, err = List(rt, "repo")
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Manifest.Name)
		require.Equal(t, filepath.Join("repo", entry.Manifest.Name), entry.Dir)
	}
	require.Equal(t, []string{"new", "mid", "old"}, names)
}

func TestWholeOnly(t *testing.T) {
	t.Parallel()
	m := &Manifest{Units: []Unit{{Covers: engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "a"}}}}}
	require.False(t, m.WholeOnly())
	m.Units = append(m.Units, Unit{Covers: engine.Coverage{Kind: engine.CoverAll}})
	require.False(t, m.WholeOnly(), "definitions of everything beside the rows of each table")
	require.True(t, (&Manifest{Snapshot: true, Units: m.Units[1:]}).WholeOnly())
}

func TestFilterOf(t *testing.T) {
	t.Parallel()
	require.Equal(t, Filter{Where: "x > 1", Limit: 3}, FilterOf(engine.RowFilter{Where: "x > 1", Limit: 3}))
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("x", 3600))
	f := FilterOf(engine.RowFilter{TimeColumn: "created_at", Since: since})
	require.Equal(t, "created_at", f.TimeColumn)
	require.True(t, f.Since.Equal(since))
	require.Equal(t, time.UTC, f.Since.Location())
	require.Nil(t, f.Until)
}

func TestUnitName(t *testing.T) {
	t.Parallel()
	require.Equal(t, "data orders#2", Unit{Phase: "data", Covers: engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "orders"}}, Chunk: 2}.Name())
	require.Equal(t, "views", Unit{Phase: "views", Covers: engine.Coverage{Kind: engine.CoverViews}}.Name())
}

func TestCompression(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]Compression{"": Zstd, "zstd": Zstd, "gzip": Gzip, "none": None} {
		got, err := ParseCompression(in)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err := ParseCompression("xz")
	require.ErrorContains(t, err, `unknown compression "xz"`)

	for name, want := range map[string]Compression{"a.sql.zst": Zstd, "a.SQL.GZ": Gzip, "a.sql": None, "a": None} {
		require.Equal(t, want, ForFile(name), name)
	}
	for _, c := range []Compression{Zstd, Gzip, None} {
		var buf bytes.Buffer
		w, err := c.Writer(&buf)
		require.NoError(t, err)
		_, err = io.WriteString(w, "hello, hello, hello")
		require.NoError(t, err)
		require.NoError(t, w.Close())
		r, err := c.Reader(&buf)
		require.NoError(t, err)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		require.Equal(t, "hello, hello, hello", string(got), c)
	}
	_, err = Compression("xz").Writer(io.Discard)
	require.Error(t, err)
	_, err = Compression("xz").Reader(bytes.NewReader(nil))
	require.Error(t, err)
}

// The table a unit covers is one string on disk, as every backup of format 2
// has it. It becomes the table of the manifest that is called so.
func TestReadManifest_TheTablesUnitsCover(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	require.NoError(t, rt.WriteFile("b/manifest.json", []byte(`{
		"format": 2, "name": "b", "created_at": "2026-12-01T10:00:00Z",
		"engine": "postgres", "server_version": "PostgreSQL 18.1", "source": "dev", "database": "shop",
		"compression": "zstd", "snapshot": false, "partial": true,
		"tables": [{"schema": "audit", "name": "log"}, {"name": "dotted.name"}, {"name": "orders"}],
		"units": [
			{"phase": "data", "covers": {"kind": "table", "table": "audit.log"}, "file": "units/0001-data-audit.log.sql.zst", "bytes": 5, "size": 4, "sha256": "aa"},
			{"phase": "data", "covers": {"kind": "table", "table": "dotted.name"}, "chunk": 1, "parallel": true, "file": "units/0002.sql.zst", "bytes": 5, "size": 4, "sha256": "bb"},
			{"phase": "data", "covers": {"kind": "table", "table": "orders"}, "file": "units/0003.sql.zst", "bytes": 5, "size": 4, "sha256": "cc"},
			{"phase": "triggers", "covers": {"kind": "triggers", "table": "crm.notes"}, "file": "units/0004.sql.zst", "bytes": 5, "size": 4, "sha256": "dd"},
			{"phase": "views", "covers": {"kind": "views"}, "cleanup": "DROP VIEW v;", "file": "units/0005.sql.zst", "bytes": 5, "size": 4, "sha256": "ee"}
		]}`), 0o600))
	m, err := ReadManifest(rt, "b")
	require.NoError(t, err)
	var covered []engine.Object
	for _, unit := range m.Units {
		covered = append(covered, unit.Covers.Table)
	}
	require.Equal(t, []engine.Object{
		{Schema: "audit", Name: "log"},
		{Name: "dotted.name"},
		{Name: "orders"},
		{Schema: "crm", Name: "notes"}, // not among the tables
		{},
	}, covered)
	require.Equal(t, Unit{
		Phase: "data", Covers: engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: "dotted.name"}}, Chunk: 1, Parallel: true,
		File: "units/0002.sql.zst", Bytes: 5, Size: 4, SHA256: "bb",
	}, m.Units[1])
	require.Equal(t, "DROP VIEW v;", m.Units[4].Cleanup)
}

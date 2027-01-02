package archive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func newKey(t testing.TB) *age.HybridIdentity {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	require.NoError(t, err)
	return id
}

func olderKey(t testing.TB) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity() //nolint:staticcheck // the older kind is accepted
	require.NoError(t, err)
	return id
}

// writeEncrypted is writeBackup, encrypted for recipients.
func writeEncrypted(t *testing.T, rt *toolkit.Runtime, dir string, compression Compression, recipients ...age.Recipient) *Manifest {
	t.Helper()
	require.NoError(t, Create(rt, dir))
	m := &Manifest{
		Format: FormatVersion, Name: filepath.Base(dir), CreatedAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		Engine: engine.MariaDB, Database: "shop", Compression: compression, Encrypted: true, Tables: []engine.Object{{Name: "orders"}},
	}
	for i, unit := range units {
		w, err := CreateUnit(rt, dir, i, unit.unit, compression, recipients...)
		require.NoError(t, err)
		_, err = io.WriteString(w, unit.content)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		m.Units = append(m.Units, w.Entry())
	}
	require.NoError(t, WriteManifest(rt, dir, m, recipients...))
	return m
}

// requireNothingInTheOpen looks for what a backup must not say through every
// name and file below dir.
func requireNothingInTheOpen(t *testing.T, rt *toolkit.Runtime, dir string) {
	t.Helper()
	host, err := rt.HostPath(dir)
	require.NoError(t, err)
	files := 0
	require.NoError(t, filepath.WalkDir(host, func(path string, d os.DirEntry, err error) error {
		require.NoError(t, err)
		if d.IsDir() {
			return nil
		}
		files++
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		rel, err := filepath.Rel(host, path)
		require.NoError(t, err)
		for _, word := range []string{"orders", "odd_name", "odd name", "schema", "CREATE", "INSERT", "mariadb"} {
			require.NotContains(t, rel, word)
			require.NotContains(t, string(data), word, rel)
		}
		return nil
	}))
	require.Equal(t, len(units)+1, files)
}

func TestEncryptedRoundTrip(t *testing.T) {
	t.Parallel()
	for _, compression := range []Compression{Zstd, Gzip, None} {
		t.Run(string(compression), func(t *testing.T) {
			t.Parallel()
			rt := sandbox.NewSandbox(t, nil).Runtime()
			one, two, other := newKey(t), newKey(t), newKey(t)
			written := writeEncrypted(t, rt, "b", compression, one.Recipient(), two.Recipient())
			require.Equal(t, filepath.Join("units", "0001.age"), written.Units[0].File)
			requireNothingInTheOpen(t, rt, "b")

			yes, err := IsEncrypted(rt, "b")
			require.NoError(t, err)
			require.True(t, yes)
			_, err = ReadManifest(rt, "b")
			require.ErrorIs(t, err, ErrNeedsKey)
			_, err = ReadManifest(rt, "b", other)
			require.ErrorIs(t, err, ErrWrongKey)
			require.NotErrorIs(t, err, ErrCorrupt)

			for _, id := range []age.Identity{one, two} {
				m, err := ReadManifest(rt, "b", other, id)
				require.NoError(t, err)
				require.Equal(t, written, m)
				require.Len(t, m.Checksum, 64)
				require.NoError(t, Verify(t.Context(), rt, "b", m))
				var out bytes.Buffer
				_, err = Extract(t.Context(), rt, "b", m, &out, id)
				require.NoError(t, err)
				require.Equal(t, "CREATE TABLE orders;\nINSERT INTO x VALUES (1);\n", out.String())
				_, err = OpenUnit(rt, "b", m, m.Units[0])
				require.ErrorIs(t, err, ErrNeedsKey)
				_, err = OpenUnit(rt, "b", m, m.Units[0], other)
				require.ErrorIs(t, err, ErrWrongKey)
			}
		})
	}
}

// The files of an encrypted backup are what a plain one stores, for the age
// program to give back.
func TestEncryptedFilesAreAgeFiles(t *testing.T) {
	t.Parallel()
	rt := sandbox.NewSandbox(t, nil).Runtime()
	id := newKey(t)
	m := writeEncrypted(t, rt, "b", Zstd, id.Recipient())
	data, err := rt.ReadFile(filepath.Join("b", m.Units[0].File))
	require.NoError(t, err)
	plain, err := age.Decrypt(bytes.NewReader(data), id)
	require.NoError(t, err)
	sql, err := Zstd.Reader(plain)
	require.NoError(t, err)
	got, err := io.ReadAll(sql)
	require.NoError(t, err)
	require.Equal(t, units[0].content, string(got))
}

func TestEncryptedDamage(t *testing.T) {
	t.Parallel()
	id := newKey(t)
	damage := func(t *testing.T, file string, change func([]byte) []byte) (*toolkit.Runtime, *Manifest) {
		rt := sandbox.NewSandbox(t, nil).Runtime()
		m := writeEncrypted(t, rt, "b", Zstd, id.Recipient())
		data, err := rt.ReadFile(filepath.Join("b", file))
		require.NoError(t, err)
		require.NoError(t, rt.WriteFile(filepath.Join("b", file), change(data), 0o600))
		return rt, m
	}
	changes := map[string]func([]byte) []byte{
		"changed at the end":   func(d []byte) []byte { d[len(d)-1] ^= 1; return d },
		"changed at the start": func(d []byte) []byte { d[3] ^= 1; return d },
		"cut off":              func(d []byte) []byte { return d[:len(d)-20] },
		"longer":               func(d []byte) []byte { return append(d, 'x') },
		"empty":                func([]byte) []byte { return nil },
	}
	for name, change := range changes {
		t.Run("manifest "+name, func(t *testing.T) {
			t.Parallel()
			rt, _ := damage(t, "manifest.json.age", change)
			_, err := ReadManifest(rt, "b", id)
			require.ErrorIs(t, err, ErrCorrupt)
		})
		t.Run("unit "+name, func(t *testing.T) {
			t.Parallel()
			rt, m := damage(t, "units/0001.age", change)
			require.ErrorIs(t, Verify(t.Context(), rt, "b", m), ErrCorrupt)
			_, err := Extract(t.Context(), rt, "b", m, io.Discard, id)
			require.Error(t, err)
		})
	}
	t.Run("units exchanged", func(t *testing.T) {
		t.Parallel()
		rt := sandbox.NewSandbox(t, nil).Runtime()
		m := writeEncrypted(t, rt, "b", Zstd, id.Recipient())
		data, err := rt.ReadFile("b/units/0002.age")
		require.NoError(t, err)
		require.NoError(t, rt.WriteFile("b/units/0001.age", data, 0o600))
		require.ErrorIs(t, Verify(t.Context(), rt, "b", m), ErrCorrupt)
		// Without verifying it is still not taken for the other.
		_, err = Extract(t.Context(), rt, "b", m, io.Discard, id)
		require.ErrorIs(t, err, ErrCorrupt)
	})
	t.Run("both manifests", func(t *testing.T) {
		t.Parallel()
		rt := sandbox.NewSandbox(t, nil).Runtime()
		writeEncrypted(t, rt, "b", Zstd, id.Recipient())
		require.NoError(t, rt.WriteFile("b/manifest.json", []byte(`{}`), 0o600))
		_, err := ReadManifest(rt, "b", id)
		require.ErrorIs(t, err, ErrCorrupt)
	})
	t.Run("a manifest that lies", func(t *testing.T) {
		t.Parallel()
		rt := sandbox.NewSandbox(t, nil).Runtime()
		require.NoError(t, rt.WriteFile("b/manifest.json", []byte(`{"format": 2, "engine": "mariadb", "compression": "zstd", "encrypted": true}`), 0o600))
		_, err := ReadManifest(rt, "b", id)
		require.ErrorIs(t, err, ErrCorrupt)
		require.Error(t, WriteManifest(rt, "b", &Manifest{Encrypted: true}))
		require.Error(t, WriteManifest(rt, "b", &Manifest{}, id.Recipient()))
	})
}

// A file that changes after it was verified is found out when it is read.
func TestOpenUnit_ChecksWhatItReads(t *testing.T) {
	t.Parallel()
	rt := sandbox.NewSandbox(t, nil).Runtime()
	m := writeBackup(t, rt, "b", None, time.Now())
	require.NoError(t, Verify(t.Context(), rt, "b", m))
	require.NoError(t, rt.WriteFile(filepath.Join("b", m.Units[0].File), []byte("DROP   TABLE orders;\n"), 0o600))
	r, err := OpenUnit(rt, "b", m, m.Units[0])
	require.NoError(t, err)
	_, err = io.ReadAll(r)
	require.ErrorIs(t, err, ErrCorrupt)
	require.NoError(t, r.Close())
}

func TestEncrypt(t *testing.T) {
	t.Parallel()
	for _, compression := range []Compression{Zstd, Gzip, None} {
		t.Run(string(compression), func(t *testing.T) {
			t.Parallel()
			rt := sandbox.NewSandbox(t, nil).Runtime()
			id := newKey(t)
			m := writeBackup(t, rt, "plain", compression, time.Now().UTC())
			open := func(u Unit) (io.ReadCloser, error) { return openFile(rt, "plain", u.File) }
			made, err := Encrypt(t.Context(), rt, m, open, "b", id.Recipient())
			require.NoError(t, err)
			requireNothingInTheOpen(t, rt, "b")

			read, err := ReadManifest(rt, "b", id)
			require.NoError(t, err)
			require.Equal(t, made.Checksum, read.Checksum)
			require.NoError(t, Verify(t.Context(), rt, "b", read))
			require.Equal(t, m.Bytes(), read.Bytes())
			require.Equal(t, m.Units[1].Covers, read.Units[1].Covers)
			require.False(t, m.Encrypted, "the one given is not changed")
			var out bytes.Buffer
			_, err = Extract(t.Context(), rt, "b", read, &out, id)
			require.NoError(t, err)
			require.Equal(t, "CREATE TABLE orders;\nINSERT INTO x VALUES (1);\n", out.String())

			_, err = Encrypt(t.Context(), rt, read, open, "again", id.Recipient())
			require.Error(t, err)
			_, err = Encrypt(t.Context(), rt, m, open, "again")
			require.Error(t, err)
			_, err = Encrypt(t.Context(), rt, m, open, "b", id.Recipient())
			require.ErrorIs(t, err, ErrExists)
			_, err = ReadManifest(rt, "b", id)
			require.NoError(t, err, "what was there stays")
		})
	}
	t.Run("leaves nothing behind", func(t *testing.T) {
		t.Parallel()
		rt := sandbox.NewSandbox(t, nil).Runtime()
		id := newKey(t)
		m := writeBackup(t, rt, "plain", Zstd, time.Now())
		broken := errors.New("broken")
		for name, open := range map[string]func(Unit) (io.ReadCloser, error){
			"broken": func(u Unit) (io.ReadCloser, error) {
				if u.File == m.Units[1].File {
					return nil, broken
				}
				return openFile(rt, "plain", u.File)
			},
			"another file": func(Unit) (io.ReadCloser, error) { return openFile(rt, "plain", m.Units[1].File) },
		} {
			_, err := Encrypt(t.Context(), rt, m, open, "b", id.Recipient())
			require.Error(t, err, name)
			if name == "another file" {
				require.ErrorIs(t, err, ErrCorrupt)
			}
			_, err = rt.Stat("b", false)
			require.Error(t, err, name)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := Encrypt(ctx, rt, m, func(u Unit) (io.ReadCloser, error) { return openFile(rt, "plain", u.File) }, "b", id.Recipient())
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestList_Unreadable(t *testing.T) {
	t.Parallel()
	rt := sandbox.NewSandbox(t, nil).Runtime()
	mine, other := newKey(t), newKey(t)
	writeBackup(t, rt, "repo/plain", Zstd, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, rt.WriteFile("repo/junk/manifest.json", []byte("{"), 0o600))
	calls := 0
	keys := func() []age.Identity { calls++; return []age.Identity{mine} }
	_, err := List(rt, "repo", keys)
	require.NoError(t, err)
	require.Zero(t, calls, "nothing is encrypted, so no key is asked for")

	writeEncrypted(t, rt, "repo/mine", Zstd, mine.Recipient())
	writeEncrypted(t, rt, "repo/theirs", Zstd, other.Recipient())
	entries, err := List(rt, "repo", keys)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	var names []string
	for _, e := range entries {
		names = append(names, filepath.Base(e.Dir))
		require.Equal(t, e.Manifest == nil, e.Err != nil)
	}
	require.Equal(t, []string{"mine", "plain", "junk", "theirs"}, names)
	require.ErrorIs(t, entries[2].Err, ErrCorrupt)
	require.ErrorIs(t, entries[3].Err, ErrWrongKey)

	entries, err = List(rt, "repo", nil)
	require.NoError(t, err)
	require.ErrorIs(t, entries[2].Err, ErrNeedsKey)
}

func TestKeys(t *testing.T) {
	t.Parallel()
	hybrid, older := newKey(t), olderKey(t)
	for _, key := range []string{hybrid.Recipient().String(), older.Recipient().String()} {
		r, err := ParseRecipient(" " + key + "\n")
		require.NoError(t, err)
		require.NoError(t, CheckRecipients(r, r))
		for _, bad := range []string{key[:len(key)-1], key + " " + key, key + "\n" + key, strings.ToUpper(key)} {
			_, err = ParseRecipient(bad)
			require.ErrorIs(t, err, ErrKey)
		}
	}
	for _, private := range []string{hybrid.String(), older.String()} {
		_, err := ParseRecipient(private)
		require.ErrorContains(t, err, "private key")
		require.NotContains(t, err.Error(), private[16:])

		ids, err := ParseIdentities("# created: today\r\n\r\n  " + private + "  \r\n")
		require.NoError(t, err)
		require.Len(t, ids, 1)
		public, err := PublicKey(ids[0])
		require.NoError(t, err)
		require.Contains(t, []string{hybrid.Recipient().String(), older.Recipient().String()}, public)

		for _, bad := range []string{private[:30], private + "X", "hello " + private} {
			_, err = ParseIdentities(bad)
			require.ErrorIs(t, err, ErrKey)
			require.NotContains(t, err.Error(), private[16:30])
		}
	}
	for _, bad := range []string{"", "ssh-ed25519 AAAA", "-----BEGIN AGE ENCRYPTED FILE-----\n", "age-encryption.org/v1\n"} {
		_, err := ParseIdentities(bad)
		require.ErrorIs(t, err, ErrKey)
		_, err = ParseRecipient(bad)
		require.ErrorIs(t, err, ErrKey)
	}
	require.NoError(t, CheckRecipients())
	require.ErrorContains(t, CheckRecipients(hybrid.Recipient(), older.Recipient()), "keys of one kind")
	require.ErrorIs(t, CheckRecipients(nil), ErrKey)
}

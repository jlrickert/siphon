package config

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func serviceWith(t *testing.T, configYAML string) (*Service, *Config) {
	t.Helper()
	svc := newService(t)
	writeTier(t, svc, TierUser, configYAML)
	cfg, err := svc.Config(true)
	require.NoError(t, err)
	return svc, cfg
}

func TestBackupRoot(t *testing.T) {
	t.Parallel()
	// Without backup_dir, backups go under siphon's data directory.
	svc, cfg := serviceWith(t, "")
	require.Equal(t, filepath.Join(svc.Paths.DataRoot, "backups"), svc.BackupRoot(cfg))
	require.Equal(t, filepath.Join(svc.Paths.DataRoot, "backups"), svc.BackupRoot(nil))

	svc, cfg = serviceWith(t, "backup_dir: /srv/backups\n")
	require.Equal(t, "/srv/backups", svc.BackupRoot(cfg))

	// A relative one is taken from the project root, and ~ is the home.
	svc, cfg = serviceWith(t, "backup_dir: rel/backups\n")
	require.Equal(t, filepath.Join(svc.Paths.Root, "rel", "backups"), svc.BackupRoot(cfg))
	svc, cfg = serviceWith(t, "backup_dir: ~/backups\n")
	home, err := svc.Runtime.GetHome()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, "backups"), svc.BackupRoot(cfg))
}

func TestBackupDir_NameOrPath(t *testing.T) {
	t.Parallel()
	svc, _ := serviceWith(t, "backup_dir: /srv/backups\n")
	require.NoError(t, svc.Runtime.Mkdir("/srv/backups/prod-shop", 0o755, true))
	require.NoError(t, svc.Runtime.WriteFile("/srv/backups/a-file", []byte("x"), 0o600))

	dir, err := svc.BackupDir("prod-shop")
	require.NoError(t, err)
	require.Equal(t, "/srv/backups/prod-shop", dir)

	for _, name := range []string{"nope", "a-file"} {
		_, err = svc.BackupDir(name)
		require.ErrorIs(t, err, ErrNoSuchBackup)
		require.ErrorContains(t, err, name+" in /srv/backups")
		require.ErrorContains(t, err, "./"+name)
	}
	_, err = svc.BackupDir("")
	require.ErrorContains(t, err, "no backup named")

	// Anything with a separator is a path, whether or not it exists.
	for _, ref := range []string{"./nope", "/elsewhere/b", "rel/b", "..", "."} {
		dir, err = svc.BackupDir(ref)
		require.NoError(t, err)
		require.Equal(t, ref, dir)
	}
	home, _ := svc.Runtime.GetHome()
	dir, err = svc.BackupDir("~/b")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, "b"), dir)
}

func TestIsBackupPath(t *testing.T) {
	t.Parallel()
	for ref, want := range map[string]bool{
		"prod-shop-2026": false, "./x": true, "a/b": true, `a\b`: true, "~": true, "~/b": true, ".": true, "..": true,
	} {
		require.Equal(t, want, IsBackupPath(ref), ref)
	}
}

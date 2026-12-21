package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// ErrNoSuchBackup is a backup name with no backup of that name in the
// backup directory.
var ErrNoSuchBackup = errors.New("no such backup")

// BackupRoot returns the directory backups go in: backup_dir, with a leading
// ~ expanded and a relative path taken from the project root, or backups
// under siphon's data directory, so backups need no configuration.
func (s *Service) BackupRoot(cfg *Config) string {
	if cfg == nil || cfg.BackupDir == nil || *cfg.BackupDir == "" {
		return filepath.Join(s.Paths.DataRoot, "backups")
	}
	home, _ := s.Runtime.GetHome()
	dir := ExpandPath(*cfg.BackupDir, home)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(s.Paths.Root, dir)
	}
	return dir
}

// IsBackupPath reports whether a backup reference is a path rather than the
// name of a backup in the backup directory: it holds a path separator, or
// starts with ~, or is . or ..
func IsBackupPath(ref string) bool {
	return strings.ContainsAny(ref, `/\`) || strings.HasPrefix(ref, "~") || ref == "." || ref == ".."
}

// BackupDir resolves a backup reference to the backup's directory. A path
// is taken as it is, with a leading ~ expanded, whether or not it exists. A
// name is a backup in the backup directory, which must exist.
func (s *Service) BackupDir(ref string) (string, error) {
	if ref == "" {
		return "", errors.New("no backup named")
	}
	if IsBackupPath(ref) {
		home, _ := s.Runtime.GetHome()
		return ExpandPath(ref, home), nil
	}
	cfg, err := s.Config(true)
	if err != nil {
		return "", err
	}
	root := s.BackupRoot(cfg)
	dir := filepath.Join(root, ref)
	if info, err := s.Runtime.Stat(dir, true); err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: %s in %s (a path needs a /, as ./%s)", ErrNoSuchBackup, ref, root, ref)
	}
	return dir, nil
}

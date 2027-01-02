package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jlrickert/cli-toolkit/toolkit"
)

// Tier names one configuration file.
type Tier string

// The tiers, least specific first.
const (
	TierUser    Tier = "user"
	TierProject Tier = "project"
	TierLocal   Tier = "local"
)

// Tiers returns the tiers in the order they are merged.
func Tiers() []Tier { return []Tier{TierUser, TierProject, TierLocal} }

// Service reads siphon's configuration, and edits its files.
type Service struct {
	Runtime *toolkit.Runtime
	Paths   *Paths
	// ConfigPath, when set, is the only file read: no tiers, and no
	// SIPHON_DEFAULT_CONNECTION.
	ConfigPath string
}

// NewService builds a Service for the project dir is in: the nearest of
// dir and its parents that holds a .siphon directory, or dir itself when
// none does (ProjectRoot). Relative paths in the configuration are taken
// from that directory.
func NewService(rt *toolkit.Runtime, dir string) (*Service, error) {
	paths, err := NewPaths(rt, ProjectRoot(rt, dir))
	if err != nil {
		return nil, err
	}
	return &Service{Runtime: rt, Paths: paths}, nil
}

// ProjectRoot returns the nearest of dir and its parents that holds a
// .siphon directory, or dir when none does.
func ProjectRoot(rt *toolkit.Runtime, dir string) string {
	dir = filepath.Clean(dir)
	for candidate := dir; ; {
		if info, err := rt.Stat(filepath.Join(candidate, "."+AppName), true); err == nil && info.IsDir() {
			return candidate
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return dir
		}
		candidate = parent
	}
}

// Load reads the configuration: the tiers merged, then
// SIPHON_DEFAULT_CONNECTION. sources lists what it was read from, in order:
// files, and the variable when it was set.
//
// A file that is missing is skipped. One that cannot be read, parsed or used is
// an error, and so is a merged configuration that does not validate: going on
// without it would run a command against other connections than the ones the
// user configured.
func (s *Service) Load() (cfg *Config, sources []string, err error) { return s.load("", nil) }

// ConfigWith returns the merged configuration as it would be if the file at
// path held data instead of what it holds, validated, so an edit can be
// checked before it is written.
func (s *Service) ConfigWith(path string, data []byte) (*Config, error) {
	merged, _, err := s.load(path, data)
	return merged, err
}

// load merges the configuration, reading data in place of the file at
// override when override is set.
func (s *Service) load(override string, data []byte) (*Config, []string, error) {
	read := func(path string) (*Config, error) {
		if override != "" && filepath.Clean(path) == filepath.Clean(override) {
			cfg, err := ParseConfig(data)
			if err != nil {
				return nil, inFile(path, err)
			}
			return cfg, nil
		}
		return ReadConfig(s.Runtime, path)
	}

	var files []string
	if s.ConfigPath != "" {
		files = []string{s.ConfigPath}
	} else {
		for _, tier := range Tiers() {
			path, err := s.TierPath(tier)
			if err != nil {
				return nil, nil, err
			}
			files = append(files, path)
		}
	}

	merged := &Config{}
	var sources []string
	for _, path := range files {
		cfg, err := read(path)
		if errors.Is(err, os.ErrNotExist) && s.ConfigPath == "" {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		merged = MergeConfig(merged, cfg)
		sources = append(sources, path)
	}
	if err := merged.Validate(); err != nil {
		return nil, nil, err
	}
	if s.ConfigPath == "" {
		if name := s.Runtime.Env().Get(EnvDefaultConnection); name != "" {
			if _, ok := merged.Connections[name]; !ok {
				return nil, nil, &Error{Problems: []Problem{{Path: EnvDefaultConnection, Text: fmt.Sprintf("%s is not a connection", name)}}}
			}
			merged = MergeConfig(merged, &Config{DefaultConnection: &name})
			sources = append(sources, EnvDefaultConnection)
		}
	}
	return merged, sources, nil
}

// ReadConfig reads one configuration file (ParseConfig). A file that does
// not exist is an error that is os.ErrNotExist.
func ReadConfig(rt *toolkit.Runtime, path string) (*Config, error) {
	data, err := rt.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("config %s: %w", path, os.ErrNotExist)
		}
		return nil, fmt.Errorf("reading config %s: %w", path, err)
	}
	cfg, err := ParseConfig(data)
	if err != nil {
		return nil, inFile(path, err)
	}
	return cfg, nil
}

// inFile says which file a parse error is in.
func inFile(path string, err error) error {
	var cfgErr *Error
	if errors.As(err, &cfgErr) {
		located := *cfgErr
		located.File = path
		return &located
	}
	return fmt.Errorf("config %s: %w", path, err)
}

// Resolver returns a Resolver over cfg, which reads the environment of the
// runtime and takes relative paths from the project root.
func (s *Service) Resolver(cfg *Config) *Resolver {
	home, _ := s.Runtime.GetHome()
	return &Resolver{Config: cfg, Getenv: s.Runtime.Env().Get, Home: home, Root: s.Paths.Root}
}

// TierPath returns the file a tier is stored in.
func (s *Service) TierPath(tier Tier) (string, error) {
	switch tier {
	case TierUser:
		return s.Paths.UserConfig(), nil
	case TierProject:
		return s.Paths.ProjectConfig(), nil
	case TierLocal:
		return s.Paths.LocalConfig(), nil
	}
	return "", fmt.Errorf("unknown config tier %q: want user, project or local", tier)
}

// EditPath returns the file an edit of tier changes: the one file given
// with ConfigPath, when it is set.
func (s *Service) EditPath(tier Tier) (string, error) {
	if s.ConfigPath != "" {
		return s.ConfigPath, nil
	}
	return s.TierPath(tier)
}

// BackupRoot returns the directory backups go in: backup_dir, with a leading
// ~ expanded and a relative path taken from the project root, or backups
// under siphon's data directory, so backups need no configuration.
func (s *Service) BackupRoot(cfg *Config) string {
	if cfg.BackupDir == nil {
		return filepath.Join(s.Paths.DataRoot, "backups")
	}
	return s.Path(*cfg.BackupDir)
}

// Path is a path of the configuration: with a leading ~ expanded, and a
// relative one taken from the project root.
func (s *Service) Path(p string) string {
	home, _ := s.Runtime.GetHome()
	p = ExpandPath(p, home)
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.Paths.Root, p)
	}
	return p
}

// EditTier reads one tier's file, applies edit to it and writes it back, so
// that what edit did not change stays as it was, comments included. A missing
// file is taken as empty. Nothing is written when edit fails, or when the
// configuration the edited file makes, merged with the others, does not
// validate. It returns the file's path.
func (s *Service) EditTier(tier Tier, edit func(*Config) error) (string, error) {
	path, err := s.EditPath(tier)
	if err != nil {
		return "", err
	}
	data, err := s.Runtime.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("reading config %s: %w", path, err)
	}
	cfg, err := ParseConfig(data)
	if err != nil {
		return "", inFile(path, err)
	}
	if err := edit(cfg); err != nil {
		return "", err
	}
	out, err := encodeOnto(cfg, data)
	if err != nil {
		return "", fmt.Errorf("config %s: %w", path, err)
	}
	if _, err := s.ConfigWith(path, out); err != nil {
		return "", err
	}
	if err := s.Write(path, out); err != nil {
		return "", err
	}
	return path, nil
}

package config

import (
	"path/filepath"
	"strings"

	"github.com/jlrickert/cli-toolkit/appctx"
	"github.com/jlrickert/cli-toolkit/toolkit"
)

// Paths are where siphon keeps its files: the user's configuration, state
// and data directories, and the project root with its .siphon directory.
type Paths struct {
	*appctx.AppPaths
}

// NewPaths returns siphon's paths for the project rooted at root.
func NewPaths(rt *toolkit.Runtime, root string) (*Paths, error) {
	appPaths, err := appctx.NewAppPaths(rt, root, AppName)
	if err != nil {
		return nil, err
	}
	return &Paths{AppPaths: appPaths}, nil
}

// UserConfig is the user's configuration file.
func (p *Paths) UserConfig() string { return filepath.Join(p.ConfigRoot, "config.yaml") }

// ProjectConfig is the project's configuration file.
func (p *Paths) ProjectConfig() string { return filepath.Join(p.LocalConfigRoot, "config.yaml") }

// LocalConfig is the project's local configuration file, kept out of
// version control.
func (p *Paths) LocalConfig() string { return filepath.Join(p.LocalConfigRoot, "config.local.yaml") }

// ExpandPath expands a leading ~ in a path to the given home directory.
// If the path does not start with ~, it is returned unchanged.
func ExpandPath(path, home string) string {
	if path == "" || home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		return filepath.Join(home, path[2:])
	}
	return path
}

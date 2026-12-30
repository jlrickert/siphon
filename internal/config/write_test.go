package config

import (
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

const commented = `# yaml-language-server: $schema=../schemas/siphon-config.json
#
# The team's connections.
default_connection: src
connections:
  # Where the data comes from.
  src:
    engine: mariadb
    host: maria-src # on the stack's network
    port: 3306
  dst: {engine: mariadb, host: maria-dst}
transfers:
  # Every night.
  nightly:
    from: src # the source
    to: dst
`

func readTier(t *testing.T, svc *Service, tier Tier) string {
	t.Helper()
	path, err := svc.TierPath(tier)
	require.NoError(t, err)
	data, err := svc.Runtime.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

// Adding a connection and removing it again gives back the file as it was,
// comments and all, transfer profiles included.
func TestEditTier_KeepsTheFile(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierProject, commented)

	_, err := svc.EditTier(TierProject, func(cfg *Config) error {
		cfg.Connections["new"] = &ConnectionConfig{Engine: kind(engine.PostgreSQL), Host: ptr("elsewhere")}
		return nil
	})
	require.NoError(t, err)
	require.Contains(t, readTier(t, svc, TierProject), "  dst: {engine: mariadb, host: maria-dst}\n  new:\n    engine: postgresql\n    host: elsewhere\ntransfers:\n")

	_, err = svc.EditTier(TierProject, func(cfg *Config) error {
		delete(cfg.Connections, "new")
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, commented, readTier(t, svc, TierProject))
}

func TestEditTier_ChangedValueKeepsItsComment(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierProject, commented)

	_, err := svc.EditTier(TierProject, func(cfg *Config) error {
		cfg.Connections["src"].Host = ptr("maria-new")
		return nil
	})
	require.NoError(t, err)
	data := readTier(t, svc, TierProject)
	require.Contains(t, data, "    host: maria-new # on the stack's network\n")
	require.Contains(t, data, "  # Where the data comes from.\n")
	require.Contains(t, data, "    from: src # the source\n")
}

func TestEditTier_NewFileIsTheOwnersOnly(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	path, err := svc.EditTier(TierLocal, func(cfg *Config) error {
		cfg.Connections = map[string]*ConnectionConfig{"a": {Engine: kind(engine.SQLite), Path: ptr("a.db")}}
		cfg.DefaultConnection = ptr("a")
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "default_connection: a\nconnections:\n  a:\n    engine: sqlite\n    path: a.db\n", readTier(t, svc, TierLocal))
	info, err := svc.Runtime.Stat(path, true)
	require.NoError(t, err)
	require.Equal(t, "-rw-------", info.Mode().Perm().String())
}

func TestEditTier_KeepsTheFilesMode(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierProject, commented)
	path, _ := svc.TierPath(TierProject)
	require.NoError(t, svc.Runtime.Chmod(path, 0o644))
	_, err := svc.EditTier(TierProject, func(cfg *Config) error { return nil })
	require.NoError(t, err)
	info, err := svc.Runtime.Stat(path, true)
	require.NoError(t, err)
	require.Equal(t, "-rw-r--r--", info.Mode().Perm().String())
}

// An edit that would leave the configuration unusable is not written.
func TestEditTier_RefusesAnInvalidResult(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierProject, commented)

	_, err := svc.EditTier(TierProject, func(cfg *Config) error {
		delete(cfg.Connections, "src")
		return nil
	})
	require.ErrorContains(t, err, "default_connection: src is not a connection")
	require.Equal(t, commented, readTier(t, svc, TierProject))

	_, err = svc.EditTier(TierProject, func(cfg *Config) error {
		cfg.Connections["dst"].Path = ptr("x.db")
		return nil
	})
	require.ErrorContains(t, err, "host and path are ways to give where the database is")
	require.Equal(t, commented, readTier(t, svc, TierProject))
}

func TestMarshalConfig(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfig([]byte(commented))
	require.NoError(t, err)
	data, err := MarshalConfig(cfg)
	require.NoError(t, err)
	again, err := ParseConfig(data)
	require.NoError(t, err)
	require.Equal(t, cfg.Connections, again.Connections)
	require.Contains(t, string(data), "transfers:\n  nightly:\n")
}

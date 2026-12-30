package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func writeTier(t *testing.T, svc *Service, tier Tier, content string) {
	t.Helper()
	path, err := svc.TierPath(tier)
	require.NoError(t, err)
	require.NoError(t, svc.Runtime.WriteFile(path, []byte(content), 0o600))
}

func newService(t *testing.T) *Service {
	t.Helper()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	root, err := rt.Getwd()
	require.NoError(t, err)
	svc, err := NewService(rt, root)
	require.NoError(t, err)
	return svc
}

func TestConfig_TiersMergeMostSpecificLast(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierUser, "default_connection: a\nconnections:\n  a: {engine: mariadb, host: one, password_env: A_PW}\n  b: {engine: sqlite, path: b.db}\n")
	writeTier(t, svc, TierProject, "default_connection: b\n")
	writeTier(t, svc, TierLocal, "connections:\n  a: {host: two, password_command: [pass, a]}\n")

	cfg, sources, err := svc.Load()
	require.NoError(t, err)
	require.Equal(t, "b", *cfg.DefaultConnection)
	require.Equal(t, "two", *cfg.Connections["a"].Host)
	require.Equal(t, engine.MariaDB, *cfg.Connections["a"].Engine)
	// The local tier's password_command replaces the user tier's password_env.
	require.Nil(t, cfg.Connections["a"].PasswordEnv)
	require.Equal(t, []string{"pass", "a"}, cfg.Connections["a"].PasswordCommand)

	user, _ := svc.TierPath(TierUser)
	project, _ := svc.TierPath(TierProject)
	local, _ := svc.TierPath(TierLocal)
	require.Equal(t, []string{user, project, local}, sources)
}

func TestConfig_NoFilesIsAnEmptyConfig(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	cfg, sources, err := svc.Load()
	require.NoError(t, err)
	require.Empty(t, cfg.Connections)
	require.Empty(t, sources)
}

// A file that cannot be read as configuration stops the command: running on
// with the tiers below it would act on other connections than the user set.
func TestConfig_ABrokenFileIsAnError(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierProject, "default_connection: project\n")
	writeTier(t, svc, TierLocal, "connections: [not, a, map\n")

	_, _, err := svc.Load()
	require.ErrorContains(t, err, "config.local.yaml")
}

func TestConfig_UnknownKeysNameTheirFile(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierProject, "connections:\n  a:\n    engine: mariadb\n    pasword: secret\n")

	_, _, err := svc.Load()
	path, _ := svc.TierPath(TierProject)
	var cfgErr *Error
	require.True(t, errors.As(err, &cfgErr))
	require.Equal(t, path, cfgErr.File)
	require.Equal(t, "config "+path+": line 4: connections.a.pasword: unknown key (did you mean password?)", err.Error())
}

// The merged configuration is validated when it is loaded: a connection one
// tier leaves incomplete is an error, one another tier completes is not.
func TestConfig_ValidatedOnLoad(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierLocal, "connections:\n  prod: {database: staging}\n")
	_, _, err := svc.Load()
	require.ErrorContains(t, err, "connections.prod: no engine")

	writeTier(t, svc, TierUser, "connections:\n  prod: {url: 'mariadb://app@db/shop'}\n")
	cfg, _, err := svc.Load()
	require.NoError(t, err)
	resolver := &Resolver{Config: cfg}
	target, err := resolver.Resolve("prod", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, "staging", target.Database)
}

func TestConfig_EnvironmentIsTheLastTier(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierLocal, "default_connection: local\nconnections:\n  local: {engine: sqlite, path: a.db}\n  from-env: {engine: sqlite, path: b.db}\n")
	require.NoError(t, svc.Runtime.Env().Set(EnvDefaultConnection, "from-env"))

	cfg, sources, err := svc.Load()
	require.NoError(t, err)
	require.Equal(t, "from-env", *cfg.DefaultConnection)
	require.Equal(t, EnvDefaultConnection, sources[len(sources)-1])

	require.NoError(t, svc.Runtime.Env().Set(EnvDefaultConnection, "nope"))
	_, _, err = svc.Load()
	require.ErrorContains(t, err, "SIPHON_DEFAULT_CONNECTION: nope is not a connection")
}

func TestConfig_ConfigPathIsTheOnlyFile(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierUser, "default_connection: user\nconnections:\n  user: {engine: sqlite, path: a.db}\n")
	root := svc.Paths.Root
	svc.ConfigPath = filepath.Join(root, "only.yaml")
	require.NoError(t, svc.Runtime.Env().Set(EnvDefaultConnection, "user"))

	_, _, err := svc.Load()
	require.ErrorIs(t, err, os.ErrNotExist, "a file given by name must exist")

	require.NoError(t, svc.Runtime.WriteFile(svc.ConfigPath, []byte("connections:\n  only: {engine: sqlite, path: o.db}\n"), 0o600))
	cfg, sources, err := svc.Load()
	require.NoError(t, err)
	require.Equal(t, []string{"only"}, sortedKeys(cfg.Connections))
	require.Nil(t, cfg.DefaultConnection)
	require.Equal(t, []string{svc.ConfigPath}, sources)
	path, err := svc.EditPath(TierLocal)
	require.NoError(t, err)
	require.Equal(t, svc.ConfigPath, path)
}

func TestConfigWith_ChecksAnEditBeforeItIsWritten(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierUser, "connections:\n  a: {engine: mariadb, host: db}\n")
	path, _ := svc.TierPath(TierLocal)

	cfg, err := svc.ConfigWith(path, []byte("connections:\n  a: {database: shop}\n"))
	require.NoError(t, err)
	require.Equal(t, "shop", *cfg.Connections["a"].Database)

	_, err = svc.ConfigWith(path, []byte("connections:\n  a: {path: x.db}\n"))
	require.ErrorContains(t, err, "connections.a.path: is only for sqlite connections")
	_, err = svc.ConfigWith(path, []byte("connections:\n  a: {hots: x}\n"))
	require.ErrorContains(t, err, "config.local.yaml: line 2: connections.a.hots")
}

// Run from deep inside a project, siphon still finds the project's
// configuration, and relative paths in it are the project's.
func TestNewService_FindsTheProjectAbove(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	root, err := rt.Getwd()
	require.NoError(t, err)
	project := filepath.Join(root, "project")
	require.NoError(t, rt.WriteFile(filepath.Join(project, ".siphon", "config.yaml"),
		[]byte("connections:\n  lite: {engine: sqlite, path: data/app.db}\n"), 0o600))
	deep := filepath.Join(project, "src", "deep")
	require.NoError(t, rt.Mkdir(deep, 0o755, true))

	svc, err := NewService(rt, deep)
	require.NoError(t, err)
	require.Equal(t, project, svc.Paths.Root)
	cfg, _, err := svc.Load()
	require.NoError(t, err)
	target, err := svc.Resolver(cfg).Resolve("lite", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, filepath.Join(project, "data", "app.db"), target.Address.Path)
}

func TestService_ResolverReadsTheRuntimesEnvironment(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	writeTier(t, svc, TierUser, "connections:\n  a: {url: 'mariadb://app@db/shop', password_env: A_PW}\n")
	require.NoError(t, svc.Runtime.Env().Set("A_PW", "from-runtime"))
	cfg, _, err := svc.Load()
	require.NoError(t, err)
	target, err := svc.Resolver(cfg).Resolve("a", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, engine.Password{Value: "from-runtime"}, target.Credential)
}

func TestProjectRoot_NoProjectIsTheDirectoryItself(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	root, err := rt.Getwd()
	require.NoError(t, err)
	dir := filepath.Join(root, "a", "b")
	require.Equal(t, dir, ProjectRoot(rt, dir))
}

func TestTierPath(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	path, err := svc.TierPath(TierProject)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(svc.Paths.Root, ".siphon", "config.yaml"), path)
	path, err = svc.TierPath(TierLocal)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(svc.Paths.Root, ".siphon", "config.local.yaml"), path)
	path, err = svc.TierPath(TierUser)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(svc.Paths.ConfigRoot, "config.yaml"), path)
	_, err = svc.TierPath("system")
	require.ErrorContains(t, err, "unknown config tier")
}

func TestBackupRoot(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	home, err := svc.Runtime.GetHome()
	require.NoError(t, err)
	for data, want := range map[string]string{
		"":                            filepath.Join(svc.Paths.DataRoot, "backups"),
		"backup_dir: /srv/backups\n":  "/srv/backups",
		"backup_dir: rel/backups\n":   filepath.Join(svc.Paths.Root, "rel", "backups"),
		"backup_dir: \"~/backups\"\n": filepath.Join(home, "backups"),
	} {
		cfg, err := ParseConfig([]byte(data))
		require.NoError(t, err)
		require.Equal(t, want, svc.BackupRoot(cfg), data)
	}
}

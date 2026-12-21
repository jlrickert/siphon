package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/config"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/ops"
	"github.com/jlrickert/siphon/secret"
	"github.com/stretchr/testify/require"
)

// cheap keeps a vault quick to make in a test.
var cheap = secret.Params{Time: 1, Memory: 64, Threads: 1}

// stackConfig is the repository's own .siphon/config.yaml.
func stackConfig(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", ".siphon", "config.yaml"))
	require.NoError(t, err)
	return data
}

// seeded is a sandbox whose configuration is the stack's, with the stack's
// environment: its state at /state and the vault in it.
type seeded struct {
	t   *testing.T
	rt  *toolkit.Runtime
	svc *config.Service
	out *bytes.Buffer
}

func newSeeded(t *testing.T) *seeded {
	t.Helper()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	wd, err := rt.Getwd()
	require.NoError(t, err)
	svc, err := config.NewService(rt, wd)
	require.NoError(t, err)
	path := svc.Paths.UserConfig()
	require.NoError(t, rt.Mkdir(filepath.Dir(path), 0o700, true))
	require.NoError(t, rt.WriteFile(path, stackConfig(t), 0o600))
	require.NoError(t, rt.Set(envState, "/state"))
	require.NoError(t, rt.Set(ops.EnvVault, "/state/vault"))
	out := &bytes.Buffer{}
	require.NoError(t, rt.SetStream(&toolkit.Stream{In: &bytes.Buffer{}, Out: out, Err: out}))
	return &seeded{t: t, rt: rt, svc: svc, out: out}
}

func (s *seeded) seed() error {
	s.out.Reset()
	return seed(context.Background(), s.rt, ops.Options{Runtime: s.rt, Config: s.svc, VaultParams: cheap})
}

// vault opens the vault the seed wrote.
func (s *seeded) vault() *secret.Vault {
	s.t.Helper()
	data, err := s.rt.ReadFile("/state/vault")
	require.NoError(s.t, err)
	v, err := secret.Open(data, []byte(passphrase))
	require.NoError(s.t, err)
	s.t.Cleanup(v.Close)
	return v
}

// The entries are bound to the *-vault connections' addresses, as siphon
// secret set --for binds them: the port filled in, the SSH host and its
// configuration file part of the binding. Sources are allowed, and
// destinations asked about.
func TestSeed_BindsTheVaultConnections(t *testing.T) {
	s := newSeeded(t)
	require.NoError(t, s.seed())
	require.Contains(t, s.out.String(), "Wrote /state/vault.")

	remote := secret.Route{Host: "siphon-remote", ConfigFile: "/state/ssh/config"}
	want := map[string]secret.Entry{
		"src":       {Bound: secret.Binding{Kind: engine.MariaDB, Host: "maria-src", Port: 3306, User: "siphon"}, Policy: secret.PolicyAllow},
		"pg-src":    {Bound: secret.Binding{Kind: engine.PostgreSQL, Host: "pg-src", Port: 5432, User: "siphon"}, Policy: secret.PolicyAllow},
		"remote":    {Bound: secret.Binding{Kind: engine.MariaDB, Host: "localhost", Port: 3306, User: "siphon", SSH: remote}, Policy: secret.PolicyAllow},
		"remote-pg": {Bound: secret.Binding{Kind: engine.PostgreSQL, Host: "localhost", Port: 5432, User: "siphon", SSH: remote}, Policy: secret.PolicyAllow},
		"dst":       {Bound: secret.Binding{Kind: engine.MariaDB, Host: "maria-dst", Port: 3306, User: "siphon"}, Policy: secret.PolicyAsk},
		"pg-dst":    {Bound: secret.Binding{Kind: engine.PostgreSQL, Host: "pg-dst", Port: 5432, User: "siphon"}, Policy: secret.PolicyAsk},
	}
	v := s.vault()
	require.ElementsMatch(t, []string{"src", "pg-src", "remote", "remote-pg", "dst", "pg-dst"}, v.Names())
	for name, w := range want {
		got, ok := v.Get(name)
		require.True(t, ok, name)
		require.Equal(t, w.Bound, got.Bound, name)
		require.Equal(t, w.Policy, got.Policy, name)
		require.Equal(t, stackPassword, string(got.Password), name)
	}
	require.NotContains(t, s.out.String(), stackPassword)
}

// Seeding again keeps the vault and what else it holds: an agent on it
// stays unlocked.
func TestSeed_KeepsAVaultUnderItsPassphrase(t *testing.T) {
	s := newSeeded(t)
	require.NoError(t, s.seed())
	v := s.vault()
	require.NoError(t, v.Set("mine", secret.Entry{
		Bound:    secret.Binding{Kind: engine.MariaDB, Host: "db", Port: 3306, User: "me"},
		Password: []byte("my own"),
	}))
	sealed, err := v.Seal()
	require.NoError(t, err)
	require.NoError(t, s.rt.WriteFile("/state/vault", sealed, 0o600))

	require.NoError(t, s.seed())
	require.NotContains(t, s.out.String(), "Replacing")
	_, ok := s.vault().Get("mine")
	require.True(t, ok)
}

// A vault the passphrase does not open is replaced, and the seed says so.
func TestSeed_ReplacesAVaultUnderAnotherPassphrase(t *testing.T) {
	s := newSeeded(t)
	other, err := secret.New([]byte("not siphon"), cheap)
	require.NoError(t, err)
	sealed, err := other.Seal()
	require.NoError(t, err)
	other.Close()
	require.NoError(t, s.rt.Mkdir("/state", 0o700, true))
	require.NoError(t, s.rt.WriteFile("/state/vault", sealed, 0o600))

	require.NoError(t, s.seed())
	require.Contains(t, s.out.String(), "Replacing /state/vault")
	require.Len(t, s.vault().Names(), len(entries))
}

// The seed writes only a vault in the stack's state: outside the tools
// container, or pointed elsewhere, it writes nothing.
func TestSeed_WritesOnlyTheStacksVault(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"no state":          {envState: "", ops.EnvVault: "/state/vault"},
		"no vault":          {envState: "/state", ops.EnvVault: ""},
		"vault elsewhere":   {envState: "/state", ops.EnvVault: "/home/me/.local/share/siphon/vault"},
		"the state itself":  {envState: "/state", ops.EnvVault: "/state"},
		"a way out of it":   {envState: "/state", ops.EnvVault: "/state/../vault"},
		"a name like state": {envState: "/state", ops.EnvVault: "/state-other/vault"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSeeded(t)
			for k, v := range env {
				if v == "" {
					s.rt.Unset(k)
				} else {
					require.NoError(t, s.rt.Set(k, v))
				}
			}
			require.Error(t, s.seed())
			for _, path := range []string{"/state/vault", "/vault", "/home/me/.local/share/siphon/vault", "/state-other/vault"} {
				_, err := s.rt.Stat(path, false)
				require.ErrorIs(t, err, os.ErrNotExist, path)
			}
		})
	}
}

// Every connection that names a secret has an entry, and every entry is a
// connection's.
func TestSeed_CoversEverySecretOfTheConfiguration(t *testing.T) {
	cfg, err := config.ParseConfig(stackConfig(t))
	require.NoError(t, err)
	named := map[string]string{}
	for name, c := range cfg.Connections {
		if c.Secret != nil {
			named[*c.Secret] = name
		}
	}
	seeded := map[string]string{}
	for _, e := range entries {
		seeded[e.Name] = e.For
	}
	require.Equal(t, named, seeded)
}

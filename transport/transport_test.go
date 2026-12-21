//go:build unix

package transport

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/sshtest"
	"github.com/stretchr/testify/require"
)

// In auto mode the ssh program is used whenever there is one.
func TestOpen_AutoPrefersTheProgram(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	program := sshProgram(t)
	require.NoError(t, f.rt.Set("PATH", filepath.Dir(program)))

	route := f.route(engine.SSHProgram)
	route.Client = engine.SSHAuto
	hop, err := New(f.rt, Options{TempDir: f.root}).Open(context.Background(), route, f.far)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hop.Close() })
	require.IsType(t, &programHop{}, hop)

	route.Client = ""
	hop, err = New(f.rt, Options{TempDir: f.root}).Open(context.Background(), route, f.far)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hop.Close() })
	require.IsType(t, &programHop{}, hop)
}

// Without an ssh program, auto is siphon's own client, and a host that
// needs the program cannot be reached.
func TestOpen_AutoWithoutAProgram(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	require.NoError(t, f.rt.Set("PATH", t.TempDir()))

	hop, err := New(f.rt, Options{TempDir: f.root}).Open(context.Background(), f.route(engine.SSHAuto), f.far)
	require.NoError(t, err)
	require.IsType(t, &builtinHop{}, hop)
	conn, err := hop.Dial(context.Background())
	require.NoError(t, err)
	require.Equal(t, "echo: hi", sshtest.RoundTrip(t, conn, "hi"))
	require.NoError(t, hop.Close())

	config, err := f.rt.ReadFile("/keys/config")
	require.NoError(t, err)
	require.NoError(t, f.rt.WriteFile("/keys/config", append(config, "  ProxyJump bastion\n"...), 0o600))
	_, err = New(f.rt, Options{TempDir: f.root}).Open(context.Background(), f.route(engine.SSHAuto), f.far)
	require.ErrorIs(t, err, ErrNeedsSSHProgram)
	require.ErrorIs(t, err, ErrNoSSHProgram)
	require.ErrorContains(t, err, "ssh hop: needs the ssh program: hop sets ProxyJump, and no ssh program is installed")

	// Asked for by name, the builtin client refuses it too, and the
	// program cannot be had.
	_, err = New(f.rt, Options{TempDir: f.root}).Open(context.Background(), f.route(engine.SSHBuiltin), f.far)
	require.ErrorIs(t, err, ErrNeedsSSHProgram)
	require.NotErrorIs(t, err, ErrNoSSHProgram)
	_, err = New(f.rt, Options{TempDir: f.root}).Open(context.Background(), f.route(engine.SSHProgram), f.far)
	require.ErrorIs(t, err, ErrNoSSHProgram)
	requireEmpty(t, f.root)
}

// builtin is siphon's own client even where there is an ssh program.
func TestOpen_BuiltinByName(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	program := sshProgram(t)
	hop, err := New(f.rt, Options{Program: program, TempDir: f.root}).Open(context.Background(), f.route(engine.SSHBuiltin), f.far)
	require.NoError(t, err)
	require.IsType(t, &builtinHop{}, hop)
	require.NoError(t, hop.Close())
}

func TestOpen_Refuses(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	hopper := New(f.rt, Options{TempDir: f.root})
	good := f.route(engine.SSHBuiltin)

	routes := map[string]engine.SSHRoute{
		"no ssh host":           {},
		"ssh host is an option": {Host: "-oProxyCommand=evil"},
		"ssh user is an option": {Host: "hop", User: "-oProxyCommand=evil"},
		"a space in the host":   {Host: "hop -v"},
		"port out of range":     {Host: "hop", Port: 70000},
		"unknown client":        {Host: "hop", Client: "putty"},
	}
	for name, route := range routes {
		_, err := hopper.Open(context.Background(), route, f.far)
		require.Error(t, err, name)
	}

	fars := map[string]engine.Address{
		"no host":           {Port: 3306},
		"no port":           {Host: "localhost"},
		"port out of range": {Host: "localhost", Port: 70000},
		"a socket":          {Socket: "/run/mysqld/mysqld.sock"},
		"a file":            {Path: "/data/app.db"},
	}
	for name, far := range fars {
		_, err := hopper.Open(context.Background(), good, far)
		require.Error(t, err, name)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := hopper.Open(ctx, good, f.far)
	require.ErrorIs(t, err, context.Canceled)
	requireEmpty(t, f.root)
}

func TestSocketPath(t *testing.T) {
	t.Parallel()
	root := newRoot(t)
	dir, err := newSocketDir(root)
	require.NoError(t, err)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	path, err := socketPath(dir, ".s.PGSQL.5432", 0)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, ".s.PGSQL.5432"), path)

	for _, bad := range []string{"", ".", "..", "../x", "a/b"} {
		_, err := socketPath(dir, bad, 0)
		require.ErrorContains(t, err, "invalid socket name", bad)
	}
	long := make([]byte, maxSocketPath)
	for i := range long {
		long[i] = 'x'
	}
	_, err = socketPath(dir, string(long), 0)
	require.ErrorContains(t, err, "too long")
}

func TestLookPath(t *testing.T) {
	t.Parallel()
	f := newSSHFixture(t)
	dir := t.TempDir()
	program := filepath.Join(dir, "ssh")
	require.NoError(t, os.WriteFile(program, []byte("#!/bin/sh\n"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "plain"), nil, 0o600))
	require.NoError(t, f.rt.Set("PATH", t.TempDir()+string(filepath.ListSeparator)+dir))

	path, err := lookPath(f.rt, "ssh")
	require.NoError(t, err)
	require.Equal(t, program, path)
	_, err = lookPath(f.rt, "plain")
	require.Error(t, err, "not executable")
	_, err = lookPath(f.rt, "nope")
	require.Error(t, err)
	path, err = lookPath(f.rt, program)
	require.NoError(t, err)
	require.Equal(t, program, path)
}

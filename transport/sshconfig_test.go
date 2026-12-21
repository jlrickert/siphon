package transport

import (
	"testing"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

// Ported from the reference's TestResolveSSH.
func TestResolveSSH(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	home, err := rt.GetHome()
	require.NoError(t, err)
	require.NoError(t, rt.Mkdir(home+"/.ssh", 0o700, true))
	require.NoError(t, rt.WriteFile(home+"/.ssh/config", []byte(`
Host hop
  HostName hop.example.com
  Port 2222
  User deploy
  IdentityFile ~/.ssh/hop_key
  IdentitiesOnly yes
  UserKnownHostsFile ~/.ssh/hop_hosts
  StrictHostKeyChecking yes
  ServerAliveInterval 15

Host jump
  ProxyJump bastion

Host direct
  ProxyJump none
  User me

Host lax
  StrictHostKeyChecking accept-new

Host tokens
  HostName %h.internal

Host password
  PreferredAuthentications password

Host v6
  HostName ::1
  User me
`), 0o600))

	settings, err := ResolveSSH(rt, engine.SSHRoute{Host: "hop"})
	require.NoError(t, err)
	require.Equal(t, SSHSettings{
		Alias: "hop", HostName: "hop.example.com", Port: 2222, User: "deploy",
		IdentityFiles: []string{home + "/.ssh/hop_key"}, IdentitiesOnly: true,
		KnownHostsFiles: []string{home + "/.ssh/hop_hosts"},
	}, settings)
	require.Equal(t, "hop.example.com:2222", settings.Address())

	// What the route says itself wins.
	settings, err = ResolveSSH(rt, engine.SSHRoute{Host: "hop", Port: 22, User: "me", IdentityFile: "/k/id"})
	require.NoError(t, err)
	require.Equal(t, 22, settings.Port)
	require.Equal(t, "me", settings.User)
	require.Equal(t, []string{"/k/id"}, settings.IdentityFiles)
	require.True(t, settings.IdentitiesOnly)

	// A host the file does not mention gets ssh's defaults.
	settings, err = ResolveSSH(rt, engine.SSHRoute{Host: "other.example.com", User: "me"})
	require.NoError(t, err)
	require.Equal(t, "other.example.com:22", settings.Address())
	require.Empty(t, settings.IdentityFiles)
	require.Equal(t, []string{home + "/.ssh/known_hosts", "/etc/ssh/ssh_known_hosts"}, settings.KnownHostsFiles)

	// "none" is no proxy at all.
	settings, err = ResolveSSH(rt, engine.SSHRoute{Host: "direct"})
	require.NoError(t, err)
	require.Equal(t, "direct:22", settings.Address())

	settings, err = ResolveSSH(rt, engine.SSHRoute{Host: "v6"})
	require.NoError(t, err)
	require.Equal(t, "[::1]:22", settings.Address())

	// What it does not follow, it refuses rather than ignores.
	for host, want := range map[string]string{
		"jump":     "sets ProxyJump",
		"lax":      "StrictHostKeyChecking accept-new",
		"tokens":   "HostName with tokens",
		"password": "does not use public keys",
	} {
		_, err = ResolveSSH(rt, engine.SSHRoute{Host: host})
		require.ErrorIs(t, err, ErrNeedsSSHProgram, host)
		require.ErrorContains(t, err, want)
	}

	// A named config file is used in place of the user's.
	require.NoError(t, rt.WriteFile("/stack.conf", []byte("Host hop\n  HostName 10.0.0.9\n"), 0o600))
	settings, err = ResolveSSH(rt, engine.SSHRoute{Host: "hop", User: "me", ConfigFile: "/stack.conf"})
	require.NoError(t, err)
	require.Equal(t, "10.0.0.9:22", settings.Address())
	_, err = ResolveSSH(rt, engine.SSHRoute{Host: "hop", ConfigFile: "/missing.conf"})
	require.ErrorContains(t, err, "ssh config")

	require.NoError(t, rt.WriteFile("/match.conf", []byte("Match host hop\n  User x\n"), 0o600))
	_, err = ResolveSSH(rt, engine.SSHRoute{Host: "hop", ConfigFile: "/match.conf"})
	require.ErrorIs(t, err, ErrNeedsSSHProgram)

	require.NoError(t, rt.WriteFile("/port.conf", []byte("Host hop\n  Port many\n"), 0o600))
	_, err = ResolveSSH(rt, engine.SSHRoute{Host: "hop", User: "me", ConfigFile: "/port.conf"})
	require.ErrorContains(t, err, "is not a port")

	for _, bad := range []engine.SSHRoute{{}, {Host: "-oProxyCommand=x"}, {Host: "hop", User: "-l"}, {Host: "a b"}} {
		_, err = ResolveSSH(rt, bad)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrNeedsSSHProgram)
	}
}

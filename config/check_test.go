package config

import (
	"errors"
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func validationProblems(t *testing.T, cfg *Config) []string {
	t.Helper()
	err := cfg.Validate()
	if err == nil {
		return nil
	}
	var cfgErr *Error
	require.True(t, errors.As(err, &cfgErr))
	texts := make([]string, 0, len(cfgErr.Problems))
	for _, p := range cfgErr.Problems {
		require.Zero(t, p.Line, "a merged configuration has no lines")
		texts = append(texts, p.Error())
	}
	return texts
}

func TestValidate_CompleteConnections(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		conn *ConnectionConfig
		want string
	}{
		"no settings":         {nil, "connections.c: has no settings"},
		"no engine":           {&ConnectionConfig{Host: ptr("db")}, "connections.c: no engine: give engine, or a url"},
		"sqlite without path": {&ConnectionConfig{Engine: kind(engine.SQLite)}, "connections.c.path: a sqlite connection needs the path"},
		"sqlite with host":    {&ConnectionConfig{URL: ptr("sqlite:app.db"), Engine: nil, SSH: &SSHConfig{Host: ptr("h")}}, "connections.c.ssh: is not for a sqlite connection"},
		"sqlite database":     {&ConnectionConfig{Engine: kind(engine.SQLite), Path: ptr("a.db"), Database: ptr("main")}, "connections.c.database: is not for a sqlite connection"},
		"path on mariadb":     {&ConnectionConfig{Engine: kind(engine.MariaDB), Path: ptr("a.db")}, "connections.c.path: is only for sqlite connections"},
		"socket through ssh":  {&ConnectionConfig{Engine: kind(engine.MariaDB), Socket: ptr("/s"), SSH: &SSHConfig{Host: ptr("h")}}, "connections.c.socket: cannot be combined with ssh"},
		"ssh without host":    {&ConnectionConfig{Engine: kind(engine.MariaDB), SSH: &SSHConfig{User: ptr("u")}}, "connections.c.ssh.host: ssh needs a host"},
		"its own database":    {&ConnectionConfig{URL: ptr("mariadb://db/other"), Databases: []string{"shop"}}, "connections.c.database: other is not one of its databases (shop)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			problems := validationProblems(t, &Config{Connections: map[string]*ConnectionConfig{"c": tc.conn}})
			require.NotEmpty(t, problems)
			require.Contains(t, problems[0], tc.want)
		})
	}
}

func TestValidate_EveryProblemIsReported(t *testing.T) {
	t.Parallel()
	problems := validationProblems(t, &Config{
		DefaultConnection: ptr("missing"),
		Connections: map[string]*ConnectionConfig{
			"a": {Engine: kind(engine.SQLite)},
			"b": {Host: ptr("db")},
		},
		TableGroups: map[string]*TableGroup{"g": {Match: ptr("(")}},
	})
	require.Len(t, problems, 4)
	require.Equal(t, "default_connection: missing is not a connection", problems[0])
	require.Contains(t, problems[1], "connections.a.path")
	require.Contains(t, problems[2], "connections.b: no engine")
	require.Contains(t, problems[3], "table_groups.g.match")
}

// Validation is not a resolve: it reads no environment, so a variable that
// is not set here is no problem until the connection is used.
func TestValidate_DoesNotReadTheEnvironment(t *testing.T) {
	t.Parallel()
	cfg := &Config{Connections: map[string]*ConnectionConfig{
		"env":     {URL: ptr("mariadb://app@db/shop"), PasswordEnv: ptr("SURELY_NOT_SET_ANYWHERE")},
		"command": {URL: ptr("mariadb://app@db/shop"), PasswordCommand: []string{"/does/not/exist"}},
		"secret":  {URL: ptr("mariadb://app@db/shop"), Secret: ptr("prod")},
		"server":  {URL: ptr("postgres://app@db"), Databases: []string{"shop", "app_*"}},
		"lite":    {Engine: kind(engine.SQLite), Path: ptr("data/app.db")},
		"behind":  {Engine: kind(engine.MariaDB), SSH: &SSHConfig{Host: ptr("bastion")}},
	}}
	require.NoError(t, cfg.Validate())
	require.NoError(t, (*Config)(nil).Validate())
}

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
		"no settings":               {nil, "connections.c: has no settings"},
		"no engine":                 {&ConnectionConfig{Host: ptr("db")}, "connections.c: no engine: give engine, or a url"},
		"sqlite without path":       {&ConnectionConfig{Engine: kind(engine.SQLite)}, "connections.c.path: a sqlite connection needs the path"},
		"sqlite with host":          {&ConnectionConfig{URL: ptr("sqlite:app.db"), Engine: nil, SSH: &SSHConfig{Host: ptr("h")}}, "connections.c.ssh: is not for a sqlite connection"},
		"sqlite database":           {&ConnectionConfig{Engine: kind(engine.SQLite), Path: ptr("a.db"), Database: ptr("main")}, "connections.c.database: is not for a sqlite connection"},
		"sqlite password":           {&ConnectionConfig{Engine: kind(engine.SQLite), Path: ptr("a.db"), Password: ptr("pw")}, "connections.c.password: is not for a sqlite connection"},
		"sqlite password_env":       {&ConnectionConfig{Engine: kind(engine.SQLite), Path: ptr("a.db"), PasswordEnv: ptr("PW")}, "connections.c.password_env: is not for a sqlite connection"},
		"sqlite password_command":   {&ConnectionConfig{Engine: kind(engine.SQLite), Path: ptr("a.db"), PasswordCommand: []string{"pass"}}, "connections.c.password_command: is not for a sqlite connection"},
		"sqlite databases":          {&ConnectionConfig{Engine: kind(engine.SQLite), Path: ptr("a.db"), Databases: []string{"main"}}, "connections.c.databases: is not for a sqlite connection"},
		"database with a slash":     {&ConnectionConfig{Engine: kind(engine.MariaDB), Database: ptr("../../etc")}, "connections.c.database: names a database with / in it"},
		"database with a colon":     {&ConnectionConfig{Engine: kind(engine.MariaDB), Database: ptr("a:b")}, "connections.c.database: names a database with : in it"},
		"database with a backslash": {&ConnectionConfig{Engine: kind(engine.MariaDB), Database: ptr(`a\b`)}, `connections.c.database: names a database with \ in it`},
		"database with NUL":         {&ConnectionConfig{Engine: kind(engine.MariaDB), Database: ptr("a\x00b")}, "connections.c.database: names a database with NUL in it"},
		"empty database":            {&ConnectionConfig{Engine: kind(engine.MariaDB), Database: ptr("")}, "connections.c.database: is empty"},
		"path on mariadb":           {&ConnectionConfig{Engine: kind(engine.MariaDB), Path: ptr("a.db")}, "connections.c.path: is only for sqlite connections"},
		"socket through ssh":        {&ConnectionConfig{Engine: kind(engine.MariaDB), Socket: ptr("/s"), SSH: &SSHConfig{Host: ptr("h")}}, "connections.c.socket: cannot be combined with ssh"},
		"ssh without host":          {&ConnectionConfig{Engine: kind(engine.MariaDB), SSH: &SSHConfig{User: ptr("u")}}, "connections.c.ssh.host: ssh needs a host"},
		"its own database":          {&ConnectionConfig{URL: ptr("mariadb://db/other"), Databases: []string{"shop"}}, "connections.c.database: other is not one of its databases (shop)"},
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
		"server":  {URL: ptr("postgres://app@db"), Databases: []string{"shop", "app_*"}},
		"lite":    {Engine: kind(engine.SQLite), Path: ptr("data/app.db")},
		"behind":  {Engine: kind(engine.MariaDB), SSH: &SSHConfig{Host: ptr("bastion")}},
	}}
	require.NoError(t, cfg.Validate())
	require.NoError(t, (*Config)(nil).Validate())
}

// A name goes into the names of backups and is read back out of references.
func TestValidate_ConnectionNames(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"":         "a connection needs a name",
		"a:b":      "cannot hold a colon",
		"../up":    "cannot hold a / or \\",
		"a/b":      "cannot hold a / or \\",
		`a\b`:      "cannot hold a / or \\",
		"a\x00b":   "cannot hold a / or \\",
		"..":       "cannot start with .",
		".hidden":  "cannot start with .",
		"-rf":      "cannot start with -",
		"sqlite":   "sqlite:NAME is a file",
		"prod.eu":  "",
		"my-shop2": "",
	} {
		problems := validationProblems(t, &Config{Connections: map[string]*ConnectionConfig{
			name: {Engine: kind(engine.MariaDB), Host: ptr("db")},
		}})
		if want == "" {
			require.Empty(t, problems, "%q", name)
			continue
		}
		require.Len(t, problems, 1, "%q", name)
		require.Contains(t, problems[0], want, "%q", name)
	}
}

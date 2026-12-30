package config

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func parseProblems(t *testing.T, data string) []Problem {
	t.Helper()
	_, err := ParseConfig([]byte(data))
	require.Error(t, err)
	var cfgErr *Error
	require.True(t, errors.As(err, &cfgErr), "%v", err)
	return cfgErr.Problems
}

func TestParseConfig_EmptyIsEmpty(t *testing.T) {
	t.Parallel()
	for _, data := range []string{"", "# only a comment\n", "---\n", "~\n"} {
		cfg, err := ParseConfig([]byte(data))
		require.NoError(t, err, "%q", data)
		require.Empty(t, cfg.Connections)
	}
}

// A misspelt key is an error found in the YAML itself, with its line and
// where it is, not a setting silently left out.
func TestParseConfig_UnknownKeys(t *testing.T) {
	t.Parallel()
	problems := parseProblems(t, "connections:\n  a:\n    engine: mariadb\n    pasword: secret\n    ssh:\n      hots: bastion\nbackupdir: x\n")
	require.Equal(t, []Problem{
		{Line: 7, Path: "backupdir", Text: "unknown key (did you mean backup_dir?)"},
		{Line: 4, Path: "connections.a.pasword", Text: "unknown key (did you mean password?)"},
		{Line: 6, Path: "connections.a.ssh.hots", Text: "unknown key (did you mean host?)"},
	}, sortProblems(problems))
	problems = parseProblems(t, "table_groups:\n  core: {tables: [a], nope: 1}\n")
	require.Equal(t, "line 2: table_groups.core.nope: unknown key", problems[0].Error())
}

func TestParseConfig_RetiredKeysSayWhatToDo(t *testing.T) {
	t.Parallel()
	for key, want := range map[string]string{
		"version: \"1\"\n":                          "line 1: version: no longer read: remove it",
		"connections:\n  a: {secret: x}\n":          "line 2: connections.a.secret: siphon's vault and agent were removed: use password_command",
		"connections:\n  a: {ssh: {client: ssh}}\n": "line 2: connections.a.ssh.client: no longer read, the installed ssh program is always used: remove it",
		"repos:\n  stack: {path: x}\n":              "line 1: repos: named backup repositories were removed",
		"default_repo: stack\n":                     "line 1: default_repo: named backup repositories were removed",
		"connection_map: []\n":                      "line 1: connection_map: the connection map was removed",
		"schedules: {}\n":                           "line 1: schedules: scheduling was removed",
		"retention: {}\n":                           "line 1: retention: retention was removed",
		"policies: {}\n":                            "line 1: policies: per-surface policies were removed",
		"connections:\n  a: {name: a}\n":            "line 2: connections.a.name: a connection is named by its key",
		"fallback_connection: a\n":                  "line 1: fallback_connection: no longer read",
		"log_level: debug\nlog_file: x.log\n":       "line 1: log_level: no longer read: remove it",
	} {
		problems := parseProblems(t, key)
		require.Contains(t, problems[0].Error(), want, key)
	}
}

func TestParseConfig_KeyGivenTwice(t *testing.T) {
	t.Parallel()
	problems := parseProblems(t, "connections:\n  a: {engine: mariadb}\n  a: {engine: sqlite}\n")
	require.Equal(t, "line 3: connections.a: given twice (first on line 2)", problems[0].Error())
}

func TestParseConfig_ShapeOfTheFile(t *testing.T) {
	t.Parallel()
	require.Contains(t, parseProblems(t, "- a\n- b\n")[0].Text, "a mapping of keys, not a list")
	require.Contains(t, parseProblems(t, "default_connection: a\n---\ndefault_connection: b\n")[0].Text, "one YAML document")
	require.NotEmpty(t, parseProblems(t, "connections: [not, a, map\n"))
	// A value of the wrong type is the decoder's to report.
	problems := parseProblems(t, "connections:\n  a: {engine: mariadb, port: abc}\n")
	require.Contains(t, problems[0].Error(), "abc")
}

// Anchors and merge keys are YAML, and the keys they bring in are checked
// like any other.
func TestParseConfig_AnchorsAndMergeKeys(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfig([]byte(`
connections:
  base: &base {engine: mariadb, host: db, user: app}
  shop:
    <<: *base
    database: shop
`))
	require.NoError(t, err)
	require.Equal(t, "db", *cfg.Connections["shop"].Host)
	require.Equal(t, "shop", *cfg.Connections["shop"].Database)

	problems := parseProblems(t, "x: &x {engine: mariadb, hots: db}\n")
	require.Contains(t, problems[0].Error(), "x: unknown key")
	problems = parseProblems(t, "connections:\n  base: &b {engine: mariadb}\n  bad:\n    <<: *b\n    hots: db\n")
	require.Equal(t, "line 5: connections.bad.hots: unknown key (did you mean host?)", problems[0].Error())
}

// What one file says twice is wrong in that file, with its line.
func TestParseConfig_UnionsGivenOneWayPerFile(t *testing.T) {
	t.Parallel()
	problems := parseProblems(t, "connections:\n  a:\n    url: mariadb://db/shop\n    host: other\n    port: 3307\n")
	require.Equal(t, "line 3: connections.a.url: cannot be combined with host, port: the url gives them", problems[0].Error())

	problems = parseProblems(t, "connections:\n  a:\n    password: x\n    password_env: PROD\n")
	require.Equal(t, "line 4: connections.a.password_env: the password is given more than one way (password, password_env): keep one", problems[0].Error())

	problems = parseProblems(t, "connections:\n  a:\n    host: db\n    socket: /run/db.sock\n")
	require.Equal(t, "line 4: connections.a.socket: host and socket are ways to give where the database is: keep one", problems[0].Error())
}

func TestParseConfig_ValuesCheckedInTheirFile(t *testing.T) {
	t.Parallel()
	for data, want := range map[string]string{
		"connections:\n  a: {url: 'mariadb://app:hunter2@db/shop'}\n": "line 2: connections.a.url: holds a password",
		"connections:\n  a: {url: db.example.com}\n":                  "connections.a.url: is not a URL",
		"connections:\n  a: {url: 'oracle://db/x'}\n":                 "unknown engine: \"oracle\"",
		"connections:\n  a: {engine: oracle}\n":                       "connections.a.engine: unknown engine",
		"connections:\n  a: {port: 70000}\n":                          "connections.a.port: 70000 is not a port",
		"connections:\n  a: {password_command: []}\n":                 "connections.a.password_command: names no program",
		"connections:\n  a: {password_env: ''}\n":                     "connections.a.password_env: names no environment variable",
		"connections:\n  a: {databases: ['[oops']}\n":                 `connections.a.databases: "[oops" is not a name or a glob`,
		"connections:\n  a: {ssh: {host: -oProxyCommand=x}}\n":        "connections.a.ssh.host: cannot start with -",
		"connections:\n  a: {ssh: {host: h, user: -x}}\n":             "connections.a.ssh.user: cannot start with -",
		"connections:\n  'a:b': {engine: mariadb}\n":                  "connections.a:b: a connection's name cannot hold a colon",
		"table_groups:\n  g: {match: '('}\n":                          "table_groups.g.match",
		"table_groups:\n  g: {}\n":                                    "table_groups.g: names no tables",
		"transfers:\n  nightly: [a]\n":                                "transfers.nightly: a transfer profile is a mapping",
		"default_connection: ''\n":                                    "default_connection: is empty",
	} {
		problems := parseProblems(t, data)
		require.Contains(t, problems[0].Error(), want, data)
		require.NotContains(t, problems[0].Error(), "hunter2")
	}
}

// One file may hold part of a connection; another tier completes it.
func TestParseConfig_PartialConnectionIsFine(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfig([]byte("connections:\n  prod: {database: staging}\ndefault_connection: elsewhere\n"))
	require.NoError(t, err)
	require.Equal(t, "staging", *cfg.Connections["prod"].Database)
}

func TestParseConfig_ProfilesAreKeptAsWritten(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfig([]byte("transfers:\n  nightly:\n    from: prod\n    to: dev\n    tables: [orders]\n    whatever: kept\n"))
	require.NoError(t, err)

	type request struct {
		From   string   `yaml:"from"`
		To     string   `yaml:"to"`
		Tables []string `yaml:"tables"`
	}
	var req request
	err = cfg.Transfers["nightly"].Decode(&req)
	require.Equal(t, "line 6: whatever: unknown key", err.(*Error).Problems[0].Error())

	type wider struct {
		request  `yaml:",inline"`
		Whatever string `yaml:"whatever"`
	}
	var w wider
	require.NoError(t, cfg.Transfers["nightly"].Decode(&w))
	require.Equal(t, wider{request: request{From: "prod", To: "dev", Tables: []string{"orders"}}, Whatever: "kept"}, w)
}

func TestError_Message(t *testing.T) {
	t.Parallel()
	one := &Error{File: "/x/config.yaml", Problems: []Problem{{Line: 3, Path: "a", Text: "bad"}}}
	require.Equal(t, "config /x/config.yaml: line 3: a: bad", one.Error())
	two := &Error{Problems: []Problem{{Path: "a", Text: "bad"}, {Text: "worse"}}}
	require.Equal(t, "configuration:\n  a: bad\n  worse", two.Error())
}

func sortProblems(problems []Problem) []Problem {
	out := append([]Problem(nil), problems...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j].Path < out[i].Path {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

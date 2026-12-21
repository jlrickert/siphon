package config

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/jlrickert/siphon/engine"
	"go.yaml.in/yaml/v4"
)

// Validate checks a merged configuration without reaching anything and
// without the environment: every connection is complete and says each thing
// one way, default_connection names a connection, and every table group and
// transfer profile is well formed. It reports every problem, not only the
// first, as an *Error.
//
// It is its own pass, not a resolve of each connection: nothing is looked up
// in the environment, so a password_env that is unset here is not a problem
// until the connection is used.
func (c *Config) Validate() error {
	if c == nil {
		return nil
	}
	return problemsError("", c.problems(true))
}

// fileProblems is what one file can be faulted for on its own, before it is
// merged: a connection there may be partial, completed by another tier.
// Problems carry the line of the key they are about.
func (c *Config) fileProblems(lines map[string]int) []Problem {
	problems := c.problems(false)
	for i := range problems {
		problems[i].Line = lineOf(lines, problems[i].Path)
	}
	return problems
}

// lineOf finds the line of key, or of the nearest key above it.
func lineOf(lines map[string]int, key string) int {
	for key != "" {
		if line, ok := lines[key]; ok {
			return line
		}
		i := strings.LastIndexByte(key, '.')
		if i < 0 {
			break
		}
		key = key[:i]
	}
	return 0
}

// problems checks c. With complete, c is the whole configuration and every
// connection must be usable; without, c is one file.
func (c *Config) problems(complete bool) []Problem {
	var problems []Problem
	add := func(path, format string, args ...any) {
		problems = append(problems, Problem{Path: path, Text: fmt.Sprintf(format, args...)})
	}

	if c.DefaultConnection != nil {
		name := *c.DefaultConnection
		switch {
		case name == "":
			add("default_connection", "is empty: name a connection, or remove it")
		case complete:
			if _, ok := c.Connections[name]; !ok {
				add("default_connection", "%s is not a connection", name)
			}
		}
	}
	if c.BackupDir != nil && *c.BackupDir == "" {
		add("backup_dir", "is empty: give a directory, or remove it")
	}
	if c.BackupNameFormat != nil && *c.BackupNameFormat == "" {
		add("backup_name_format", "is empty: give a format, or remove it")
	}

	for _, name := range sortedKeys(c.Connections) {
		problems = append(problems, c.Connections[name].problems(name, complete)...)
	}
	for _, name := range sortedKeys(c.TableGroups) {
		problems = append(problems, c.TableGroups[name].problems("table_groups."+name)...)
	}
	for _, name := range sortedKeys(c.Transfers) {
		key := "transfers." + name
		p := c.Transfers[name]
		if p == nil || p.Node.Kind == 0 {
			add(key, "has no settings")
			continue
		}
		if node := resolveAlias(&p.Node); node.Kind != yaml.MappingNode {
			add(key, "a transfer profile is a mapping of settings, not %s", kindName(node))
		}
	}
	return problems
}

// problems checks one connection, named name. With complete, the
// connection is as every tier merged makes it, and must be usable.
func (c *ConnectionConfig) problems(name string, complete bool) []Problem {
	key := "connections." + name
	var problems []Problem
	add := func(field, format string, args ...any) {
		problems = append(problems, Problem{Path: join(key, field), Text: fmt.Sprintf(format, args...)})
	}

	switch {
	case name == "":
		add("", "a connection needs a name")
	case strings.Contains(name, ":"):
		add("", "a connection's name cannot hold a colon: NAME:DATABASE names a database")
	case strings.HasPrefix(name, "-"):
		add("", "a connection's name cannot start with -")
	}
	if c == nil {
		if complete {
			add("", "has no settings")
		}
		return problems
	}

	// The address: a url, or the fields.
	if c.URL != nil {
		if fields := c.addressFields(); len(fields) > 0 {
			add("url", "cannot be combined with %s: the url gives them", strings.Join(fields, ", "))
		}
		if _, err := parseURL(*c.URL, true); err != nil {
			add("url", "%s", err)
		}
	}
	if c.Engine != nil && !c.Engine.Valid() {
		add("engine", "%s", unknownEngine(string(*c.Engine)))
	}
	var located []string
	for _, f := range []struct {
		key string
		set bool
	}{{"host", c.Host != nil}, {"socket", c.Socket != nil}, {"path", c.Path != nil}} {
		if f.set {
			located = append(located, f.key)
		}
	}
	if len(located) > 1 {
		add(located[1], "%s are ways to give where the database is: keep one", strings.Join(located, " and "))
	}
	if c.Port != nil && c.Socket != nil {
		add("port", "a socket is the path of the socket file and takes no port")
	}
	for _, f := range []struct {
		key   string
		value *string
	}{{"host", c.Host}, {"socket", c.Socket}, {"path", c.Path}} {
		if f.value != nil && *f.value == "" {
			add(f.key, "is empty: give a value, or remove it")
		}
	}
	if c.Port != nil && (*c.Port < 1 || *c.Port > 65535) {
		add("port", "%d is not a port", *c.Port)
	}
	if c.User != nil && strings.HasPrefix(*c.User, "-") {
		add("user", "cannot start with -")
	}
	if c.Database != nil {
		if *c.Database == "" {
			add("database", "is empty: give a value, or remove it")
		} else if err := checkDatabaseName(*c.Database); err != nil {
			add("database", "%s", err)
		}
	}

	// The password: one way.
	if forms := c.passwordForms(); len(forms) > 1 {
		add(forms[1], "the password is given more than one way (%s): keep one", strings.Join(forms, ", "))
	}
	if c.PasswordEnv != nil && *c.PasswordEnv == "" {
		add("password_env", "names no environment variable")
	}
	if c.PasswordCommand != nil && (len(c.PasswordCommand) == 0 || c.PasswordCommand[0] == "") {
		add("password_command", "names no program")
	}
	if c.Secret != nil && *c.Secret == "" {
		add("secret", "names no entry")
	}

	for _, pattern := range c.Databases {
		if _, err := path.Match(pattern, ""); err != nil || pattern == "" {
			add("databases", "%q is not a name or a glob", pattern)
		}
	}
	if c.SSH != nil {
		problems = append(problems, c.SSH.problems(join(key, "ssh"))...)
	}
	for _, tool := range sortedKeys(c.Tools) {
		if tool == "" || c.Tools[tool] == "" {
			add("tools", "%q: give a tool's name and where it is", tool)
		}
	}

	if !complete || len(problems) > 0 {
		return problems
	}

	// What only the merged connection can be faulted for.
	addr, err := c.address()
	if err != nil {
		add("url", "%s", err)
		return problems
	}
	switch addr.kind {
	case "":
		add("", "no engine: give engine, or a url")
	case engine.SQLite:
		if addr.Path == "" {
			add("path", "a sqlite connection needs the path of its database file")
		}
		for _, f := range []struct {
			key string
			set bool
		}{
			{"host", addr.Host != ""}, {"port", addr.Port != 0}, {"socket", addr.Socket != ""},
			{"user", addr.user != ""}, {"database", addr.database != ""}, {"databases", len(c.Databases) > 0},
			{"ssh", c.SSH != nil},
		} {
			if f.set {
				add(f.key, "is not for a sqlite connection, which is one file (path)")
			}
		}
		for _, form := range c.passwordForms() {
			add(form, "is not for a sqlite connection, which is a file and has no login")
		}
	default:
		if addr.Path != "" {
			add("path", "is only for sqlite connections")
		}
		if c.SSH != nil && addr.Socket != "" {
			add("socket", "cannot be combined with ssh: give the host and port the ssh host reaches")
		}
	}
	if c.SSH != nil && c.SSH.Host == nil {
		add("ssh.host", "ssh needs a host")
	}
	if addr.database != "" && !(engine.Policy{Databases: c.Databases}).AllowsDatabase(addr.database) {
		add("database", "%s is not one of its databases (%s)", addr.database, strings.Join(c.Databases, ", "))
	}
	return problems
}

// problems checks an ssh block whose key is key.
func (s *SSHConfig) problems(key string) []Problem {
	var problems []Problem
	add := func(field, format string, args ...any) {
		problems = append(problems, Problem{Path: join(key, field), Text: fmt.Sprintf(format, args...)})
	}
	problems = append(problems, sshHostProblems(key, deref(s.Host), deref(s.User))...)
	if s.Host != nil && *s.Host == "" {
		add("host", "is empty: name the ssh host")
	}
	if s.Port != nil && (*s.Port < 1 || *s.Port > 65535) {
		add("port", "%d is not a port", *s.Port)
	}
	for _, f := range []struct {
		key   string
		value *string
	}{{"identity_file", s.IdentityFile}, {"config_file", s.ConfigFile}} {
		if f.value != nil && *f.value == "" {
			add(f.key, "is empty: give a file, or remove it")
		}
	}
	if s.Client != nil {
		if _, err := sshClient(*s.Client); err != nil {
			add("client", "%s", err)
		}
	}
	return problems
}

// sshHostProblems refuses what ssh would read as an option.
func sshHostProblems(key, host, user string) []Problem {
	var problems []Problem
	if strings.HasPrefix(host, "-") {
		problems = append(problems, Problem{Path: join(key, "host"), Text: "cannot start with -"})
	}
	if strings.HasPrefix(user, "-") {
		problems = append(problems, Problem{Path: join(key, "user"), Text: "cannot start with -"})
	}
	return problems
}

// sshClient reads an ssh client choice.
func sshClient(value string) (engine.SSHClient, error) {
	switch client := engine.SSHClient(value); client {
	case engine.SSHAuto, engine.SSHProgram, engine.SSHBuiltin:
		return client, nil
	}
	return "", fmt.Errorf("%q is not an ssh client: want auto, ssh or builtin", value)
}

// problems checks a table group whose key is key.
func (g *TableGroup) problems(key string) []Problem {
	if g == nil {
		return []Problem{{Path: key, Text: "has no settings"}}
	}
	var problems []Problem
	if g.Match != nil {
		if _, err := regexp.Compile(*g.Match); err != nil {
			problems = append(problems, Problem{Path: join(key, "match"), Text: fmt.Sprintf("%q is not a regular expression: %v", *g.Match, err)})
		}
	}
	if len(g.Tables) == 0 && deref(g.Match) == "" {
		problems = append(problems, Problem{Path: key, Text: "names no tables: give tables or match"})
	}
	if slices.Contains(g.Tables, "") || slices.Contains(g.Exclude, "") {
		problems = append(problems, Problem{Path: key, Text: "a table's name is empty"})
	}
	return problems
}

// unknownEngine says that name is no engine siphon knows.
func unknownEngine(name string) error {
	kinds := make([]string, 0, len(engine.Kinds()))
	for _, k := range engine.Kinds() {
		kinds = append(kinds, string(k))
	}
	return fmt.Errorf("%w: %q (want %s)", ErrUnknownEngine, name, strings.Join(kinds, ", "))
}

func resolveAlias(n *yaml.Node) *yaml.Node {
	for depth := 0; n.Kind == yaml.AliasNode && n.Alias != nil && depth < maxDepth; depth++ {
		n = n.Alias
	}
	return n
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

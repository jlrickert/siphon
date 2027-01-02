package config

import (
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/jlrickert/siphon/archive"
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
	f := &faults{}

	if c.DefaultConnection != nil {
		name := *c.DefaultConnection
		switch {
		case name == "":
			f.add("default_connection", "is empty: name a connection, or remove it")
		case complete:
			if _, ok := c.Connections[name]; !ok {
				f.add("default_connection", "%s is not a connection", name)
			}
		}
	}
	f.empty(setting{"backup_dir", c.BackupDir}, setting{"backup_name_format", c.BackupNameFormat})
	c.checkKeys(f)

	for _, name := range sortedKeys(c.Connections) {
		f.problems = append(f.problems, c.Connections[name].problems(name, complete)...)
	}
	for _, name := range sortedKeys(c.TableGroups) {
		f.problems = append(f.problems, c.TableGroups[name].problems("table_groups."+name)...)
	}
	for _, name := range sortedKeys(c.Transfers) {
		key := "transfers." + name
		p := c.Transfers[name]
		if p == nil || p.Node.Kind == 0 {
			f.add(key, "has no settings")
			continue
		}
		if node := resolveAlias(&p.Node); node.Kind != yaml.MappingNode {
			f.add(key, "a transfer profile is a mapping of settings, not %s", kindName(node))
		}
	}
	return f.problems
}

// checkKeys checks the keys of backups: public ones to encrypt for, and one way
// to give the private one.
func (c *Config) checkKeys(f *faults) {
	for _, key := range c.EncryptFor {
		switch {
		case key == "":
			f.add("encrypt_for", "a key is empty")
		case IsPublicKey(key):
			if _, err := archive.ParseRecipient(key); err != nil {
				f.add("encrypt_for", "%s", err)
			}
		case strings.HasPrefix(strings.ToUpper(key), "AGE-SECRET-KEY"):
			f.add("encrypt_for", "holds a private key: give its public key, and the private one with identity_file, identity_env or identity_command")
		}
	}
	if forms := c.identityForms(); len(forms) > 1 {
		f.add(forms[1], "the private key is given more than one way (%s): keep one", strings.Join(forms, ", "))
	}
	f.empty(setting{"identity_file", c.IdentityFile})
	if c.IdentityEnv != nil && *c.IdentityEnv == "" {
		f.add("identity_env", "names no environment variable")
	}
	if c.IdentityCommand != nil && (len(c.IdentityCommand) == 0 || c.IdentityCommand[0] == "") {
		f.add("identity_command", "names no program")
	}
}

// IsPublicKey reports whether an entry of encrypt_for is a key, rather than a
// file of keys.
func IsPublicKey(entry string) bool { return strings.HasPrefix(entry, "age1") }

// faults collects the problems of what is under one key.
type faults struct {
	key      string
	problems []Problem
}

// add notes a problem of field, or of the key itself when field is empty.
func (f *faults) add(field, format string, args ...any) {
	f.problems = append(f.problems, Problem{Path: join(f.key, field), Text: fmt.Sprintf(format, args...)})
}

// empty notes each of the fields given that holds nothing.
func (f *faults) empty(fields ...setting) {
	for _, s := range fields {
		if s.value != nil && *s.value == "" {
			f.add(s.key, "is empty: give a value, or remove it")
		}
	}
}

// setting is a key and its value, nil when it is not given.
type setting struct {
	key   string
	value *string
}

// problems checks one connection, named name. With complete, the
// connection is as every tier merged makes it, and must be usable.
func (c *ConnectionConfig) problems(name string, complete bool) []Problem {
	f := &faults{key: "connections." + name}
	checkConnectionName(f, name)
	if c == nil {
		if complete {
			f.add("", "has no settings")
		}
		return f.problems
	}
	c.checkAddress(f)
	c.checkPassword(f)
	for _, pattern := range c.Databases {
		if _, err := path.Match(pattern, ""); err != nil || pattern == "" {
			f.add("databases", "%q is not a name or a glob", pattern)
		}
	}
	if c.SSH != nil {
		f.problems = append(f.problems, c.SSH.problems(join(f.key, "ssh"))...)
	}
	for _, tool := range sortedKeys(c.Tools) {
		if tool == "" || c.Tools[tool] == "" {
			f.add("tools", "%q: give a tool's name and where it is", tool)
		}
	}
	if complete && len(f.problems) == 0 {
		c.checkComplete(f)
	}
	return f.problems
}

// checkConnectionName refuses a name that a reference would read as something
// else, and one that would lead out of a directory: the name of a backup
// starts with its connection's.
func checkConnectionName(f *faults, name string) {
	switch {
	case name == "":
		f.add("", "a connection needs a name")
	case strings.Contains(name, ":"):
		f.add("", "a connection's name cannot hold a colon: NAME:DATABASE names a database")
	case strings.ContainsAny(name, "/\\\x00"):
		f.add("", "a connection's name cannot hold a / or \\: backups are named after it")
	case strings.HasPrefix(name, "-"), strings.HasPrefix(name, "."):
		f.add("", "a connection's name cannot start with %s", name[:1])
	case name == "sqlite":
		f.add("", "a connection cannot be named sqlite: sqlite:NAME is a file")
	}
}

// checkAddress checks how the connection says where its database is: a url,
// or the fields, with one place among them.
func (c *ConnectionConfig) checkAddress(f *faults) {
	if c.URL != nil {
		if fields := c.addressFields(); len(fields) > 0 {
			f.add("url", "cannot be combined with %s: the url gives them", strings.Join(fields, ", "))
		}
		if _, err := parseURL(*c.URL, true); err != nil {
			f.add("url", "%s", err)
		}
	}
	if c.Engine != nil && !c.Engine.Valid() {
		f.add("engine", "%s", unknownEngine(string(*c.Engine)))
	}
	places := []setting{{"host", c.Host}, {"socket", c.Socket}, {"path", c.Path}}
	var located []string
	for _, place := range places {
		if place.value != nil {
			located = append(located, place.key)
		}
	}
	if len(located) > 1 {
		f.add(located[1], "%s are ways to give where the database is: keep one", strings.Join(located, " and "))
	}
	f.empty(places...)
	if c.Port != nil && c.Socket != nil {
		f.add("port", "a socket is the path of the socket file and takes no port")
	}
	if c.Port != nil && (*c.Port < 1 || *c.Port > 65535) {
		f.add("port", "%d is not a port", *c.Port)
	}
	if strings.HasPrefix(deref(c.User), "-") {
		f.add("user", "cannot start with -")
	}
	f.empty(setting{"database", c.Database})
	if deref(c.Database) != "" {
		if err := checkDatabaseName(*c.Database); err != nil {
			f.add("database", "%s", err)
		}
	}
}

// checkPassword checks how the connection gives its password: one way.
func (c *ConnectionConfig) checkPassword(f *faults) {
	if forms := c.passwordForms(); len(forms) > 1 {
		f.add(forms[1], "the password is given more than one way (%s): keep one", strings.Join(forms, ", "))
	}
	if c.PasswordEnv != nil && *c.PasswordEnv == "" {
		f.add("password_env", "names no environment variable")
	}
	if c.PasswordCommand != nil && (len(c.PasswordCommand) == 0 || c.PasswordCommand[0] == "") {
		f.add("password_command", "names no program")
	}
}

// checkComplete checks what only a connection as every tier merged makes it
// can be faulted for, one that is otherwise sound.
func (c *ConnectionConfig) checkComplete(f *faults) {
	addr, err := c.address()
	if err != nil {
		f.add("url", "%s", err)
		return
	}
	switch addr.kind {
	case "":
		f.add("", "no engine: give engine, or a url")
	case engine.SQLite:
		c.checkFile(f, addr)
	default:
		if addr.Path != "" {
			f.add("path", "is only for sqlite connections")
		}
		if c.SSH != nil && addr.Socket != "" {
			f.add("socket", "cannot be combined with ssh: give the host and port the ssh host reaches")
		}
	}
	if c.SSH != nil && c.SSH.Host == nil {
		f.add("ssh.host", "ssh needs a host")
	}
	if addr.database != "" && !(engine.Policy{Databases: c.Databases}).AllowsDatabase(addr.database) {
		f.add("database", "%s is not one of its databases (%s)", addr.database, strings.Join(c.Databases, ", "))
	}
}

// checkFile checks a connection that is a database file.
func (c *ConnectionConfig) checkFile(f *faults, addr address) {
	if addr.Path == "" {
		f.add("path", "a sqlite connection needs the path of its database file")
	}
	for _, not := range []struct {
		key string
		set bool
	}{
		{"host", addr.Host != ""}, {"port", addr.Port != 0}, {"socket", addr.Socket != ""},
		{"user", addr.user != ""}, {"database", addr.database != ""}, {"databases", len(c.Databases) > 0},
		{"ssh", c.SSH != nil},
	} {
		if not.set {
			f.add(not.key, "is not for a sqlite connection, which is one file (path)")
		}
	}
	for _, form := range c.passwordForms() {
		f.add(form, "is not for a sqlite connection, which is a file and has no login")
	}
}

// problems checks an ssh block whose key is key.
func (s *SSHConfig) problems(key string) []Problem {
	f := &faults{key: key, problems: sshHostProblems(key, deref(s.Host), deref(s.User))}
	f.empty(setting{"host", s.Host}, setting{"identity_file", s.IdentityFile}, setting{"config_file", s.ConfigFile})
	if s.Port != nil && (*s.Port < 1 || *s.Port > 65535) {
		f.add("port", "%d is not a port", *s.Port)
	}
	return f.problems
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
	return slices.Sorted(maps.Keys(m))
}

package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/jlrickert/siphon/engine"
)

var (
	// ErrConnectionNotFound is a reference to a connection the
	// configuration does not have.
	ErrConnectionNotFound = errors.New("connection not found")
	// ErrNoDefaultConnection is a reference that names no connection when
	// no default is configured.
	ErrNoDefaultConnection = errors.New("no connection named and no default_connection configured")
	// ErrUnknownEngine is an engine, or a URL scheme, siphon does not know.
	ErrUnknownEngine = errors.New("unknown engine")
	// ErrDatabaseNotAllowed is a reference to a database its connection's
	// databases do not include.
	ErrDatabaseNotAllowed = errors.New("database not allowed")
	// ErrPasswordEnvUnset is a password_env naming a variable that is not
	// set.
	ErrPasswordEnvUnset = errors.New("password environment variable not set")
)

// Resolver turns a reference into an engine.Target. A reference is one of:
//
//	prod                          a configured connection
//	prod:shop                     the same connection, database shop
//	:shop                         the default connection, database shop
//	(empty)                       the default connection
//	mariadb://user@host:3306/db   a target described in place
//	postgres://user@host/db       (or postgresql://)
//	sqlite:///abs/app.db          (or sqlite:rel/app.db)
//
// Resolving is pure: it reads the environment only through Getenv, and
// never runs a program, asks the agent or touches a file.
type Resolver struct {
	Config *Config
	// Getenv reads the environment, for password_env. Nil is an empty
	// environment.
	Getenv func(string) string
	// Home expands a leading ~ in paths.
	Home string
	// Root is the project root, which relative paths are taken from.
	Root string
}

// RefOptions adjust a reference from outside it. They exist for URL
// references, which have nowhere else to say these things, and override a
// connection's own values when set.
type RefOptions struct {
	// SSH names a host to go through, as [user@]host[:port].
	SSH string
	// PasswordEnv names the environment variable holding the password.
	PasswordEnv string
}

// Names returns the configured connection names, sorted.
func (r *Resolver) Names() []string {
	if r == nil || r.Config == nil {
		return nil
	}
	return sortedKeys(r.Config.Connections)
}

// Resolve returns the target ref names. Its Port is 0 when neither the
// connection nor the URL gives one: the engine's default is the caller's
// to fill in.
func (r *Resolver) Resolve(ref string, opts RefOptions) (engine.Target, error) {
	if r == nil {
		r = &Resolver{}
	}
	var t engine.Target
	var err error
	if IsURL(ref) {
		t, err = r.fromURL(ref)
	} else {
		t, err = r.fromConnection(ref)
	}
	if err != nil {
		return engine.Target{}, err
	}
	label := t.Name
	if label == "" {
		label = redactURL(ref)
	}

	if opts.SSH != "" {
		route, err := ParseSSHRef(opts.SSH)
		if err != nil {
			return engine.Target{}, fmt.Errorf("%s: %w", label, err)
		}
		if t.Kind == engine.SQLite {
			return engine.Target{}, fmt.Errorf("%s: a sqlite database is a file and cannot be reached through ssh", label)
		}
		if t.Address.Socket != "" {
			return engine.Target{}, fmt.Errorf("%s: a socket cannot be reached through ssh: give the host and port the ssh host reaches", label)
		}
		t.Via = route
	}
	if opts.PasswordEnv != "" {
		if t.Kind == engine.SQLite {
			return engine.Target{}, fmt.Errorf("%s: a sqlite database is a file and has no login to give a password to", label)
		}
		t.Credential, err = r.fromEnv(opts.PasswordEnv)
		if err != nil {
			return engine.Target{}, fmt.Errorf("%s: %w", label, err)
		}
	}

	if t.Kind != engine.SQLite && t.Address.Host == "" && t.Address.Socket == "" {
		// The database on the machine itself, or as the ssh host sees it.
		t.Address.Host = "localhost"
	}
	r.expandPaths(&t)
	return t, nil
}

// fromConnection resolves NAME, NAME:DATABASE, :DATABASE or the empty
// reference.
func (r *Resolver) fromConnection(ref string) (engine.Target, error) {
	name, database, named := strings.Cut(ref, ":")
	if named {
		if err := checkDatabaseName(database); err != nil {
			return engine.Target{}, fmt.Errorf("%q: %w", ref, err)
		}
	}
	if name == "" {
		if r.Config == nil || r.Config.DefaultConnection == nil || *r.Config.DefaultConnection == "" {
			return engine.Target{}, ErrNoDefaultConnection
		}
		name = *r.Config.DefaultConnection
	}
	var conn *ConnectionConfig
	if r.Config != nil {
		conn = r.Config.Connections[name]
	}
	if conn == nil {
		return engine.Target{}, fmt.Errorf("%w: %s", ErrConnectionNotFound, name)
	}
	if err := problemsError("", conn.problems(name, true)); err != nil {
		return engine.Target{}, err
	}
	addr, err := conn.address()
	if err != nil {
		return engine.Target{}, fmt.Errorf("%s: %w", name, err)
	}
	t := addr.target()
	t.Name = name
	t.Policy = engine.Policy{ReadOnly: deref(conn.ReadOnly), Databases: slices.Clone(conn.Databases)}
	if len(conn.Tools) > 0 {
		t.Tools = maps.Clone(conn.Tools)
	}
	if database != "" {
		if t.Kind == engine.SQLite {
			return engine.Target{}, fmt.Errorf("%s: a sqlite connection is one database file and names no other (%s)", name, database)
		}
		if !t.Policy.AllowsDatabase(database) {
			return engine.Target{}, fmt.Errorf("%s: %w: %s is not one it may use (databases: %s)", name, ErrDatabaseNotAllowed, database, strings.Join(conn.Databases, ", "))
		}
		t.Database = database
	}
	if conn.SSH != nil {
		t.Via = engine.SSHRoute{
			Host:         deref(conn.SSH.Host),
			Port:         deref(conn.SSH.Port),
			User:         deref(conn.SSH.User),
			ConfigFile:   deref(conn.SSH.ConfigFile),
			IdentityFile: deref(conn.SSH.IdentityFile),
			Client:       engine.SSHAuto,
		}
		if conn.SSH.Client != nil {
			// Checked with the connection's other problems.
			t.Via.Client, _ = sshClient(*conn.SSH.Client)
		}
	}
	if t.Credential, err = r.credential(conn); err != nil {
		return engine.Target{}, fmt.Errorf("%s: %w", name, err)
	}
	return t, nil
}

// fromURL resolves a reference given as a URL.
func (r *Resolver) fromURL(ref string) (engine.Target, error) {
	addr, err := parseURL(ref, false)
	if err != nil {
		return engine.Target{}, fmt.Errorf("%s: %w", redactURL(ref), err)
	}
	if addr.kind == engine.SQLite && addr.Path == "" {
		return engine.Target{}, fmt.Errorf("%s: a sqlite URL needs the path of its database file", redactURL(ref))
	}
	return addr.target(), nil
}

// credential says where the connection's password comes from.
func (r *Resolver) credential(conn *ConnectionConfig) (engine.Credential, error) {
	switch {
	case conn.Password != nil:
		return engine.Password{Value: *conn.Password}, nil
	case conn.PasswordEnv != nil:
		return r.fromEnv(*conn.PasswordEnv)
	case conn.PasswordCommand != nil:
		return engine.Command{Argv: slices.Clone(conn.PasswordCommand)}, nil
	case conn.Secret != nil:
		return engine.Secret{Entry: *conn.Secret}, nil
	}
	return nil, nil
}

// fromEnv reads a password from the environment variable name.
func (r *Resolver) fromEnv(name string) (engine.Credential, error) {
	var value string
	if r.Getenv != nil {
		value = r.Getenv(name)
	}
	if value == "" {
		return nil, fmt.Errorf("%w: %s", ErrPasswordEnvUnset, name)
	}
	return engine.Password{Value: value}, nil
}

// expandPaths makes the target's file paths absolute: a leading ~ is the
// home directory, and a relative path is taken from the project root. A
// tool given by its bare name is left to be looked up on the PATH.
func (r *Resolver) expandPaths(t *engine.Target) {
	t.Address.Path = r.expandPath(t.Address.Path)
	t.Address.Socket = r.expandPath(t.Address.Socket)
	t.Via.IdentityFile = r.expandPath(t.Via.IdentityFile)
	t.Via.ConfigFile = r.expandPath(t.Via.ConfigFile)
	for tool, where := range t.Tools {
		if strings.HasPrefix(where, "~") || strings.ContainsAny(where, `/\`) {
			t.Tools[tool] = r.expandPath(where)
		}
	}
}

func (r *Resolver) expandPath(path string) string {
	if path == "" {
		return ""
	}
	path = ExpandPath(path, r.Home)
	if !filepath.IsAbs(path) && r.Root != "" {
		path = filepath.Join(r.Root, path)
	}
	return path
}

// address is where a connection is: its engine, address, user and
// database, from its url or its fields.
type address struct {
	kind engine.Kind
	engine.Address
	user, database string
}

func (a address) target() engine.Target {
	return engine.Target{Kind: a.kind, Address: a.Address, User: a.user, Database: a.database}
}

// address reads the connection's address. A url has been checked to be one
// (problems).
func (c *ConnectionConfig) address() (address, error) {
	if c.URL != nil {
		return parseURL(*c.URL, true)
	}
	return address{
		kind:     deref(c.Engine),
		Address:  engine.Address{Host: deref(c.Host), Port: deref(c.Port), Socket: deref(c.Socket), Path: deref(c.Path)},
		user:     deref(c.User),
		database: deref(c.Database),
	}, nil
}

// IsURL reports whether a reference is a URL rather than a connection name.
func IsURL(ref string) bool {
	return strings.Contains(ref, "://") || strings.HasPrefix(ref, "sqlite:")
}

// parseURL reads an address from a URL; the scheme names the engine. A URL
// never carries a password, and its errors never quote it, since it might.
func parseURL(ref string, inConfig bool) (address, error) {
	if !IsURL(ref) {
		return address{}, errors.New("is not a URL: want one starting with mariadb://, postgres://, postgresql:// or sqlite")
	}
	u, err := url.Parse(ref)
	if err != nil {
		// url.Parse errors quote the input.
		return address{}, errors.New("is not a URL siphon can read")
	}
	var a address
	switch u.Scheme {
	case "mariadb":
		a.kind = engine.MariaDB
	case "postgres", "postgresql":
		a.kind = engine.PostgreSQL
	case "sqlite":
		a.kind = engine.SQLite
	default:
		return address{}, unknownEngine(u.Scheme)
	}
	if _, ok := u.User.Password(); ok {
		if inConfig {
			return address{}, errors.New("holds a password, which does not belong in a url: use password, password_env, password_command or secret")
		}
		return address{}, errors.New("holds a password, which other programs could read on the command line: name an environment variable that holds it, or use a connection")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return address{}, errors.New("takes no parameters: give the connection's settings in a connection")
	}

	if a.kind == engine.SQLite {
		// sqlite:///abs/app.db, sqlite://rel/app.db and sqlite:rel/app.db.
		switch {
		case u.Opaque != "":
			a.Path = u.Opaque
		case u.Host != "":
			a.Path = u.Host + u.Path
		default:
			a.Path = drivePath(u.Path, runtime.GOOS)
		}
		if u.User != nil {
			return address{}, errors.New("a sqlite URL names a file and has no user")
		}
		return a, nil
	}

	a.Host = u.Hostname()
	if port := u.Port(); port != "" {
		a.Port, err = strconv.Atoi(port)
		if err != nil || a.Port < 1 || a.Port > 65535 {
			return address{}, errors.New("has no valid port")
		}
	}
	if u.User != nil {
		a.user = u.User.Username()
	}
	a.database = strings.TrimPrefix(u.Path, "/")
	if a.database != "" {
		if err := checkDatabaseName(a.database); err != nil {
			return address{}, err
		}
	}
	return a, nil
}

// checkDatabaseName refuses a database name that could not be one, or that
// would reach outside a directory when a file is named after it (a backup's
// name holds its database's): an empty one, and one holding /, \, : or NUL.
func checkDatabaseName(name string) error {
	if name == "" {
		return errors.New("names an empty database: give its name after the colon, or leave the colon out")
	}
	if i := strings.IndexAny(name, "/\\:\x00"); i >= 0 {
		c := name[i : i+1]
		if c == "\x00" {
			c = "NUL"
		}
		return fmt.Errorf("names a database with %s in it: a database's name holds no /, \\, : or NUL", c)
	}
	return nil
}

// redactURL is ref fit for a message: without a password it might hold.
func redactURL(ref string) string {
	u, err := url.Parse(ref)
	if err != nil {
		if i := strings.Index(ref, "://"); i >= 0 {
			return ref[:i+3] + "…"
		}
		return "URL"
	}
	return u.Redacted()
}

// drivePath undoes what a URL does to a Windows path: sqlite:///C:/data/app.db
// has the path /C:/data/app.db, which names nothing there.
func drivePath(path, goos string) string {
	if goos != "windows" || len(path) < 3 || path[0] != '/' || path[2] != ':' {
		return path
	}
	if c := path[1] | 0x20; c < 'a' || c > 'z' {
		return path
	}
	return path[1:]
}

// ParseSSHRef reads an ssh host written as [user@]host[:port].
func ParseSSHRef(ref string) (engine.SSHRoute, error) {
	route := engine.SSHRoute{Host: ref, Client: engine.SSHAuto}
	if user, host, ok := strings.Cut(ref, "@"); ok {
		route.User, route.Host = user, host
	}
	if strings.Contains(route.Host, ":") {
		host, port, err := net.SplitHostPort(route.Host)
		if err != nil {
			return engine.SSHRoute{}, fmt.Errorf("invalid ssh host %q: want [user@]host[:port]", ref)
		}
		route.Host = host
		route.Port, err = strconv.Atoi(port)
		if err != nil || route.Port <= 0 || route.Port > 65535 {
			return engine.SSHRoute{}, fmt.Errorf("invalid ssh port in %q", ref)
		}
	}
	if route.Host == "" {
		return engine.SSHRoute{}, fmt.Errorf("invalid ssh host %q: want [user@]host[:port]", ref)
	}
	if problems := sshHostProblems("ssh", route.Host, route.User); len(problems) > 0 {
		return engine.SSHRoute{}, fmt.Errorf("invalid ssh host %q: %s", ref, problems[0].Error())
	}
	return route, nil
}

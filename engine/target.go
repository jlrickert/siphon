package engine

import (
	"net"
	"path"
	"strconv"
)

// Target is one database, or one server, as configuration resolved it:
// everything needed to reach it, and nothing live. It is plain data: no
// functions, no connections, no open files. Turning a connection name or URL
// into a Target is config's job; turning a Target into a Link is a
// Connector's.
type Target struct {
	// Name is the connection's name, for messages and for naming backups. It
	// is empty for a target given as a URL.
	Name string
	Kind Kind

	Address Address
	// User is who logs in.
	User string
	// Database is the database to work in. Empty, on an engine with Servers,
	// is the server itself.
	Database string

	// Via is the SSH host the database is reached through. The zero value
	// means none; then Address is reached directly.
	Via SSHRoute

	// Credential says where the password comes from. Nil is no password.
	Credential Credential

	Policy Policy

	// Tools overrides where a client program is found, by its canonical name
	// (mariadb-dump: /opt/mariadb/bin/mariadb-dump).
	Tools map[string]string
}

// Label names the target in messages: its connection's name, else its
// address.
func (t Target) Label() string {
	if t.Name != "" {
		return t.Name
	}
	return t.Address.String()
}

// Address is where a database is. Exactly one form is set.
type Address struct {
	// Host and Port are a server on the network. Behind an SSH host they are
	// the address as that host sees it, and Host is never looked up here.
	Host string
	Port int
	// Socket is a unix socket on the machine siphon runs on.
	Socket string
	// Path is the file of an engine that keeps a database in one (SQLite).
	Path string
}

// String is the address as a person would write it.
func (a Address) String() string {
	switch {
	case a.Path != "":
		return a.Path
	case a.Socket != "":
		return a.Socket
	case a.Port != 0:
		return net.JoinHostPort(a.Host, strconv.Itoa(a.Port))
	}
	return a.Host
}

// SSHRoute is the SSH host a database is reached through.
type SSHRoute struct {
	// Host is the SSH host, as the user's ssh configuration may name it.
	Host string
	// Port and User are left to the ssh configuration when zero.
	Port int
	User string
	// ConfigFile is an ssh configuration to read instead of ~/.ssh/config.
	ConfigFile string
	// IdentityFile is a key to offer, besides those of ssh-agent.
	IdentityFile string
}

// IsZero reports whether r names no SSH host.
func (r SSHRoute) IsZero() bool { return r.Host == "" }

// Credential is where a target's password comes from: [Password] or
// [Command]. A nil Credential is no password, or one that only the caller's
// Connector knows.
type Credential interface{ credential() }

// Password is a password given as it is. Only a Connector uses it. It never
// prints itself.
type Password struct{ Value string }

func (Password) credential() {}

// String hides the password.
func (Password) String() string { return "[password]" }

// GoString hides the password from %#v too.
func (Password) GoString() string { return "engine.Password{[hidden]}" }

// MarshalText hides the password from JSON and YAML.
func (Password) MarshalText() ([]byte, error) { return []byte("[password]"), nil }

// Command is a program whose first line of output is the password. It is run
// without a shell, when something connects and not before. What it prints is never shown, and only
// its error output goes into an error.
type Command struct{ Argv []string }

func (Command) credential() {}

// Policy is what configuration allows to be done with a target.
type Policy struct {
	// ReadOnly: nothing is written. Queries are run read-only by the server,
	// and the target is refused as a destination.
	ReadOnly bool
	// Databases, when set, are the only databases a reference to the target
	// may name: names and globs (app_*).
	Databases []string
}

// AllowsDatabase reports whether the policy lets the target name database:
// any when Databases is empty, otherwise one a name or glob in it matches.
func (p Policy) AllowsDatabase(database string) bool {
	if len(p.Databases) == 0 {
		return true
	}
	for _, pattern := range p.Databases {
		if ok, err := path.Match(pattern, database); err == nil && ok {
			return true
		}
	}
	return false
}

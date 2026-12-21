// Package config reads siphon's configuration files and resolves the
// references in them (a connection name, NAME:DATABASE, or a URL) into an
// engine.Target.
//
// It never connects to anything, runs a program or asks the agent: a
// password_command becomes an engine.Command and a secret an engine.Secret,
// which a Connector uses later. Library code is given what config resolved
// and never reads configuration itself.
package config

import (
	"github.com/jlrickert/siphon/engine"
)

const (
	// AppName is the directory name of siphon's configuration, state and
	// data directories (~/.config/siphon), and of a project's (.siphon).
	AppName = "siphon"

	// EnvDefaultConnection names the connection used when a reference names
	// none. It wins over default_connection in every file.
	EnvDefaultConnection = "SIPHON_DEFAULT_CONNECTION"
)

// Config is siphon's configuration: one file's, or every tier's merged.
// Scalars are pointers so that a key that is absent and one set to its zero
// value stay apart when tiers are merged.
type Config struct {
	// DefaultConnection is the connection a reference that names none means.
	DefaultConnection *string                      `yaml:"default_connection,omitempty" json:"default_connection,omitempty"`
	Connections       map[string]*ConnectionConfig `yaml:"connections,omitempty" json:"connections,omitempty"`
	// BackupDir is where backups are written and looked up by name: relative
	// to the project root, and by default backups under siphon's data
	// directory (Service.BackupRoot).
	BackupDir *string `yaml:"backup_dir,omitempty" json:"backup_dir,omitempty"`
	// BackupNameFormat is how a new backup's directory is named. Naming is
	// not config's: it is passed on as written.
	BackupNameFormat *string                `yaml:"backup_name_format,omitempty" json:"backup_name_format,omitempty"`
	TableGroups      map[string]*TableGroup `yaml:"table_groups,omitempty" json:"table_groups,omitempty"`
	// Transfers are transfer profiles by name, kept as written: the transfer
	// request they decode into is not config's (Profile.Decode).
	Transfers map[string]*Profile `yaml:"transfers,omitempty" json:"transfers,omitempty"`
}

// ConnectionConfig is one named connection.
//
// Its address is given one of two ways: as URL, or as the fields Engine,
// Host, Port, Socket, Path, User and Database. Its password one of four:
// Password, PasswordEnv, PasswordCommand or Secret. Each of these is a union
// that a more specific tier replaces as a whole (see MergeConfig), so a
// local file that gives a secret is not in conflict with a user file that
// gave password_env.
type ConnectionConfig struct {
	// URL gives engine, host, port, user and database in one value
	// (mariadb://app@db:3306/shop). It never holds a password.
	URL *string `yaml:"url,omitempty" json:"url,omitempty"`

	Engine *engine.Kind `yaml:"engine,omitempty" json:"engine,omitempty"`
	// Host and Port are a server on the network; behind ssh, the server as
	// the SSH host sees it. Port is left to the engine when absent.
	Host *string `yaml:"host,omitempty" json:"host,omitempty"`
	Port *int    `yaml:"port,omitempty" json:"port,omitempty"`
	// Socket is a unix socket on this machine.
	Socket *string `yaml:"socket,omitempty" json:"socket,omitempty"`
	// Path is the database file of a SQLite connection.
	Path *string `yaml:"path,omitempty" json:"path,omitempty"`
	User *string `yaml:"user,omitempty" json:"user,omitempty"`
	// Database makes the connection that one database. Without it the
	// connection is a server, and a reference names the database (dev:shop).
	Database *string `yaml:"database,omitempty" json:"database,omitempty"`

	Password *string `yaml:"password,omitempty" json:"password,omitempty"`
	// PasswordEnv names the environment variable that holds the password.
	PasswordEnv *string `yaml:"password_env,omitempty" json:"password_env,omitempty"`
	// PasswordCommand is a program and its arguments, run without a shell
	// when the connection is used, whose first line of output is the
	// password.
	PasswordCommand []string `yaml:"password_command,omitempty" json:"password_command,omitempty"`
	// Secret names the vault entry the agent logs in with. Whether a person
	// is asked first is the entry's to say, not the configuration's.
	Secret *string `yaml:"secret,omitempty" json:"secret,omitempty"`

	// Databases, when set, are the only databases a reference may name:
	// names and globs (app_*).
	Databases []string `yaml:"databases,omitempty" json:"databases,omitempty"`
	// ReadOnly: nothing is written through this connection.
	ReadOnly *bool `yaml:"readonly,omitempty" json:"readonly,omitempty"`
	// SSH is the host the database is reached through.
	SSH *SSHConfig `yaml:"ssh,omitempty" json:"ssh,omitempty"`
	// Tools overrides where a client program is found, by its canonical
	// name.
	Tools map[string]string `yaml:"tools,omitempty" json:"tools,omitempty"`
}

// SSHConfig is the SSH host a connection is reached through. The
// connection's host and port are then the database as that host sees it.
type SSHConfig struct {
	Host         *string `yaml:"host,omitempty" json:"host,omitempty"`
	Port         *int    `yaml:"port,omitempty" json:"port,omitempty"`
	User         *string `yaml:"user,omitempty" json:"user,omitempty"`
	IdentityFile *string `yaml:"identity_file,omitempty" json:"identity_file,omitempty"`
	ConfigFile   *string `yaml:"config_file,omitempty" json:"config_file,omitempty"`
	// Client is auto, ssh or builtin (engine.SSHClient).
	Client *string `yaml:"client,omitempty" json:"client,omitempty"`
}

// TableGroup is a named set of tables: a list of names, a regular
// expression (Match), or both, less Exclude.
type TableGroup struct {
	Tables  []string `yaml:"tables,omitempty" json:"tables,omitempty"`
	Match   *string  `yaml:"match,omitempty" json:"match,omitempty"`
	Exclude []string `yaml:"exclude,omitempty" json:"exclude,omitempty"`
}

// addressFields lists the address fields the connection sets, by key.
func (c *ConnectionConfig) addressFields() []string {
	var set []string
	for _, f := range []struct {
		key string
		set bool
	}{
		{"engine", c.Engine != nil}, {"host", c.Host != nil}, {"port", c.Port != nil},
		{"socket", c.Socket != nil}, {"path", c.Path != nil}, {"user", c.User != nil},
		{"database", c.Database != nil},
	} {
		if f.set {
			set = append(set, f.key)
		}
	}
	return set
}

// passwordForms lists the ways the connection gives its password, by key.
func (c *ConnectionConfig) passwordForms() []string {
	var set []string
	if c.Password != nil {
		set = append(set, "password")
	}
	if c.PasswordEnv != nil {
		set = append(set, "password_env")
	}
	if c.PasswordCommand != nil {
		set = append(set, "password_command")
	}
	if c.Secret != nil {
		set = append(set, "secret")
	}
	return set
}

func ptr[T any](v T) *T { return &v }

func deref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

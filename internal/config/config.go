// Package config reads siphon's configuration files and resolves the
// references in them (a connection name, NAME:DATABASE, or a URL) into an
// engine.Target.
//
// It never connects to anything or runs a program: a password_command becomes
// an engine.Command, which a Connector uses later. Library code is given what
// config resolved and never reads configuration itself.
//
// Things to keep true:
//
//   - The tiers, most specific last: the user's file, the project's
//     (.siphon/config.yaml in ProjectRoot), its local one
//     (.siphon/config.local.yaml), then SIPHON_DEFAULT_CONNECTION. A file that
//     is missing is skipped; one that cannot be read or parsed is an error, not
//     a tier left out. Relative paths are taken from the project root.
//   - A key siphon does not read is an error with its line, found by walking the
//     YAML against the Go types (walk). Keys earlier versions read say what to
//     do (retiredKeys).
//   - A connection's address is a url or fields, where the database is one of
//     host, socket or path, and its password one of three forms. Each is
//     replaced by a more specific tier as a whole (mergeConnection).
//   - What one file can be faulted for is checked when it is parsed, with lines;
//     whether a connection is complete, only on the merged configuration
//     (Validate). Neither reads the environment.
//   - A URL never carries a password, and no error quotes one (redactURL).
//   - The names of connections and databases go into the names of backups, so
//     they hold nothing that would lead out of a directory.
//   - An edit keeps comments, key order and the style of what did not change
//     (syncNode), and writes nothing that would not load.
//   - config knows no operation: transfer profiles are kept as written
//     (Profile) for whoever owns the request they decode into, and an engine's
//     default port is the caller's to fill in.
package config

import "github.com/jlrickert/siphon/engine"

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
	DefaultConnection *string                      `yaml:"default_connection,omitempty" json:"default_connection,omitempty" jsonschema:"the connection a reference that names none means"`
	Connections       map[string]*ConnectionConfig `yaml:"connections,omitempty" json:"connections,omitempty" jsonschema:"connections by name"`
	// BackupDir is where backups are written and looked up by name: relative
	// to the project root, and by default backups under siphon's data
	// directory (Service.BackupRoot).
	BackupDir *string `yaml:"backup_dir,omitempty" json:"backup_dir,omitempty" jsonschema:"where backups are written and looked up by name: relative to the project root, ~ for the home directory; by default backups in siphon's data directory"`
	// BackupNameFormat is how a new backup's directory is named. Naming is
	// not config's: it is passed on as written.
	BackupNameFormat *string `yaml:"backup_name_format,omitempty" json:"backup_name_format,omitempty" jsonschema:"a Go template for a new backup's name, of .Connection, .Database, .Engine, .Date and .Time; by default {{.Connection}}-{{.Database}}-{{.Date}}-{{.Time}}"`
	// EncryptFor are the age public keys backups are encrypted for. An entry
	// that is no key is a file of them (Service.Path).
	EncryptFor []string `yaml:"encrypt_for,omitempty" json:"encrypt_for,omitempty" jsonschema:"encrypt backups for these age public keys, any of whose private keys opens them: keys (age1pq1... or age1...), or files of them, relative to the project root"`
	// IdentityFile, IdentityEnv and IdentityCommand are where the age private
	// key is that opens encrypted backups: one of the three.
	IdentityFile *string `yaml:"identity_file,omitempty" json:"identity_file,omitempty" jsonschema:"the file with the age private key that opens encrypted backups: relative to the project root, ~ for the home directory"`
	IdentityEnv  *string `yaml:"identity_env,omitempty" json:"identity_env,omitempty" jsonschema:"the environment variable that holds the age private key that opens encrypted backups"`
	// IdentityCommand is a program and its arguments, run without a shell when
	// an encrypted backup is read, that prints the private key.
	IdentityCommand []string `yaml:"identity_command,omitempty" json:"identity_command,omitempty" jsonschema:"a program and its arguments, run without a shell, that prints the age private key that opens encrypted backups"`

	TableGroups map[string]*TableGroup `yaml:"table_groups,omitempty" json:"table_groups,omitempty" jsonschema:"named sets of tables, which a transfer or a backup takes by name"`
	// Transfers are transfer profiles by name, kept as written: the transfer
	// request they decode into is not config's (Profile.Decode).
	Transfers map[string]*Profile `yaml:"transfers,omitempty" json:"transfers,omitempty" jsonschema:"transfer profiles by name: the settings of a transfer, which the command line overrides"`
}

// ConnectionConfig is one named connection.
//
// Its address is given one of two ways: as URL, or as the fields Engine,
// Host, Port, Socket, Path, User and Database. Its password one of three:
// Password, PasswordEnv or PasswordCommand. Each of these is a union that a
// more specific tier replaces as a whole (see MergeConfig), so a local file
// that gives a password_command is not in conflict with a user file that gave
// password_env.
type ConnectionConfig struct {
	// URL gives engine, host, port, user and database in one value
	// (mariadb://app@db:3306/shop). It never holds a password.
	URL *string `yaml:"url,omitempty" json:"url,omitempty" jsonschema:"engine, host, port, user and database in one value (mariadb://app@db:3306/shop, sqlite:///data/app.db), never with a password; not given with those fields"`

	Engine *engine.Kind `yaml:"engine,omitempty" json:"engine,omitempty" jsonschema:"the database engine"`
	// Host and Port are a server on the network; behind ssh, the server as
	// the SSH host sees it. Port is left to the engine when absent.
	Host *string `yaml:"host,omitempty" json:"host,omitempty" jsonschema:"the server's host; with ssh, as the SSH host sees it"`
	Port *int    `yaml:"port,omitempty" json:"port,omitempty" jsonschema:"the server's port; the engine's when not given"`
	// Socket is a unix socket on this machine.
	Socket *string `yaml:"socket,omitempty" json:"socket,omitempty" jsonschema:"a unix socket on this machine, instead of host and port"`
	// Path is the database file of a SQLite connection.
	Path *string `yaml:"path,omitempty" json:"path,omitempty" jsonschema:"the database file of a sqlite connection"`
	User *string `yaml:"user,omitempty" json:"user,omitempty" jsonschema:"the user who logs in"`
	// Database makes the connection that one database. Without it the
	// connection is a server, and a reference names the database (dev:shop).
	Database *string `yaml:"database,omitempty" json:"database,omitempty" jsonschema:"the one database of the connection; without it the connection is a server, and a reference names the database (NAME:DATABASE)"`

	Password *string `yaml:"password,omitempty" json:"password,omitempty" jsonschema:"the password, written here; password_env or password_command keep it out of the file"`
	// PasswordEnv names the environment variable that holds the password.
	PasswordEnv *string `yaml:"password_env,omitempty" json:"password_env,omitempty" jsonschema:"the environment variable that holds the password"`
	// PasswordCommand is a program and its arguments, run without a shell
	// when the connection is used, whose first line of output is the
	// password.
	PasswordCommand []string `yaml:"password_command,omitempty" json:"password_command,omitempty" jsonschema:"a program and its arguments, run without a shell, whose first line of output is the password"`

	// Databases, when set, are the only databases a reference may name:
	// names and globs (app_*).
	Databases []string `yaml:"databases,omitempty" json:"databases,omitempty" jsonschema:"the only databases a reference may name: names and globs (app_*)"`
	// ReadOnly: nothing is written through this connection.
	ReadOnly *bool `yaml:"readonly,omitempty" json:"readonly,omitempty" jsonschema:"refuse every write through this connection"`
	// SSH is the host the database is reached through.
	SSH *SSHConfig `yaml:"ssh,omitempty" json:"ssh,omitempty" jsonschema:"the SSH host the database is reached through"`
	// Tools overrides where a client program is found, by its canonical
	// name.
	Tools map[string]string `yaml:"tools,omitempty" json:"tools,omitempty" jsonschema:"where a client program is found, by its name (mariadb-dump: /opt/bin/mariadb-dump)"`
}

// SSHConfig is the SSH host a connection is reached through. The
// connection's host and port are then the database as that host sees it.
type SSHConfig struct {
	Host         *string `yaml:"host,omitempty" json:"host,omitempty" jsonschema:"the SSH host, or a Host of the ssh configuration"`
	Port         *int    `yaml:"port,omitempty" json:"port,omitempty" jsonschema:"the SSH host's port"`
	User         *string `yaml:"user,omitempty" json:"user,omitempty" jsonschema:"the user on the SSH host"`
	IdentityFile *string `yaml:"identity_file,omitempty" json:"identity_file,omitempty" jsonschema:"the private key to log in with"`
	ConfigFile   *string `yaml:"config_file,omitempty" json:"config_file,omitempty" jsonschema:"the ssh configuration file to read instead of ~/.ssh/config"`
}

// TableGroup is a named set of tables: a list of names, a regular
// expression (Match), or both, less Exclude.
type TableGroup struct {
	Tables  []string `yaml:"tables,omitempty" json:"tables,omitempty" jsonschema:"table names and globs"`
	Match   *string  `yaml:"match,omitempty" json:"match,omitempty" jsonschema:"a regular expression that table names match"`
	Exclude []string `yaml:"exclude,omitempty" json:"exclude,omitempty" jsonschema:"tables to leave out: names and globs"`
}

// identityForms lists the ways the private key is given, by key.
func (c *Config) identityForms() []string {
	var set []string
	if c.IdentityFile != nil {
		set = append(set, "identity_file")
	}
	if c.IdentityEnv != nil {
		set = append(set, "identity_env")
	}
	if c.IdentityCommand != nil {
		set = append(set, "identity_command")
	}
	return set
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

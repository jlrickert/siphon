package config

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func testResolver() *Resolver {
	return &Resolver{
		Home: "/home/me",
		Root: "/work/project",
		Getenv: func(key string) string {
			return map[string]string{"PROD_PW": "s3cret"}[key]
		},
		Config: &Config{
			DefaultConnection: ptr("prod"),
			Connections: map[string]*ConnectionConfig{
				"prod": {
					Engine:      kind(engine.MariaDB),
					Host:        ptr("db.example.com"),
					Port:        ptr(3310),
					User:        ptr("app"),
					PasswordEnv: ptr("PROD_PW"),
					Database:    ptr("shop"),
					ReadOnly:    ptr(true),
				},
				"behind": {
					Engine:   kind(engine.PostgreSQL),
					User:     ptr("app"),
					Password: ptr("plain"),
					SSH: &SSHConfig{
						Host:         ptr("bastion"),
						User:         ptr("deploy"),
						Port:         ptr(2222),
						IdentityFile: ptr("~/.ssh/id_ed25519"),
						ConfigFile:   ptr("stack/ssh_config"),
						Client:       ptr("ssh"),
					},
				},
				"lite":  {Engine: kind(engine.SQLite), Path: ptr("data/app.db")},
				"unset": {Engine: kind(engine.MariaDB), PasswordEnv: ptr("NOT_SET")},
				"bad":   {Engine: kind("oracle")},
				"sock": {
					Engine: kind(engine.MariaDB), Socket: ptr("~/run/mysqld.sock"),
					Tools: map[string]string{"mariadb": "bin/mariadb", "mariadb-dump": "mariadb-dump"},
				},
			},
		},
	}
}

func TestResolve_ConnectionName(t *testing.T) {
	t.Parallel()
	target, err := testResolver().Resolve("prod", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, engine.Target{
		Name:       "prod",
		Kind:       engine.MariaDB,
		Address:    engine.Address{Host: "db.example.com", Port: 3310},
		User:       "app",
		Database:   "shop",
		Credential: engine.Password{Value: "s3cret"},
		Policy:     engine.Policy{ReadOnly: true},
	}, target)
}

func TestResolve_DatabaseOverrideAndDefault(t *testing.T) {
	t.Parallel()
	r := testResolver()

	target, err := r.Resolve("prod:other", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, "other", target.Database)

	target, err = r.Resolve("", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, "prod", target.Name)

	target, err = r.Resolve(":other", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, "prod", target.Name)
	require.Equal(t, "other", target.Database)

	r.Config.DefaultConnection = nil
	_, err = r.Resolve("", RefOptions{})
	require.ErrorIs(t, err, ErrNoDefaultConnection)
}

// A database's name may end up in a file's name (a backup's), so a reference
// cannot name one that is empty or holds a separator, a colon or NUL, however
// it names it.
func TestResolve_DatabaseNamesAreChecked(t *testing.T) {
	t.Parallel()
	r := testResolver()
	for _, ref := range []string{
		"prod:", ":", "prod:a/b", "prod:../../etc", `prod:a\b`, "prod:a:b", "prod:a\x00b", ":a/b",
		"mariadb://db1/a%2Fb", `mariadb://db1/a%5Cb`, "mariadb://db1/a:b", "mariadb://db1/a%00b",
	} {
		_, err := r.Resolve(ref, RefOptions{})
		require.ErrorContains(t, err, "names a", ref)
	}
	_, err := r.Resolve("prod:", RefOptions{})
	require.ErrorContains(t, err, "names an empty database")
	_, err = r.Resolve("prod:../../etc", RefOptions{})
	require.ErrorContains(t, err, "names a database with / in it")
	_, err = r.Resolve("prod:a:b", RefOptions{})
	require.ErrorContains(t, err, "names a database with : in it")

	// A file's database is checked when the connection is.
	r.Config.Connections["prod"].Database = ptr("../shop")
	_, err = r.Resolve("prod", RefOptions{})
	require.ErrorContains(t, err, "connections.prod.database: names a database with / in it")
}

// The port is the engine's to default; config leaves it 0.
func TestResolve_PortIsLeftZero(t *testing.T) {
	t.Parallel()
	target, err := testResolver().Resolve("behind", RefOptions{})
	require.NoError(t, err)
	// The database as the ssh host sees it.
	require.Equal(t, engine.Address{Host: "localhost"}, target.Address)
	require.Equal(t, engine.SSHRoute{
		Host:         "bastion",
		Port:         2222,
		User:         "deploy",
		IdentityFile: "/home/me/.ssh/id_ed25519",
		ConfigFile:   "/work/project/stack/ssh_config",
		Client:       engine.SSHProgram,
	}, target.Via)
	require.Equal(t, engine.Password{Value: "plain"}, target.Credential)
}

func TestResolve_PathsAreMadeAbsolute(t *testing.T) {
	t.Parallel()
	r := testResolver()
	target, err := r.Resolve("lite", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, engine.Address{Path: "/work/project/data/app.db"}, target.Address)
	require.Nil(t, target.Credential)

	target, err = r.Resolve("sock", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, engine.Address{Socket: "/home/me/run/mysqld.sock"}, target.Address)
	// A tool given by its name alone is found on the PATH.
	require.Equal(t, map[string]string{"mariadb": "/work/project/bin/mariadb", "mariadb-dump": "mariadb-dump"}, target.Tools)
	require.Equal(t, "bin/mariadb", r.Config.Connections["sock"].Tools["mariadb"], "the configuration is not changed")
}

func TestResolve_Errors(t *testing.T) {
	t.Parallel()
	r := testResolver()

	_, err := r.Resolve("nope", RefOptions{})
	require.ErrorIs(t, err, ErrConnectionNotFound)

	_, err = r.Resolve("unset", RefOptions{})
	require.ErrorIs(t, err, ErrPasswordEnvUnset)
	require.ErrorContains(t, err, "unset: password environment variable not set: NOT_SET")

	_, err = r.Resolve("bad", RefOptions{})
	require.ErrorContains(t, err, `connections.bad.engine: unknown engine: "oracle"`)

	_, err = r.Resolve("lite", RefOptions{SSH: "bastion"})
	require.ErrorContains(t, err, "cannot be reached through ssh")
	_, err = r.Resolve("lite:other", RefOptions{})
	require.ErrorContains(t, err, "names no other")
	_, err = r.Resolve("lite", RefOptions{PasswordEnv: "PROD_PW"})
	require.ErrorContains(t, err, "has no login")
	_, err = r.Resolve("sqlite:app.db", RefOptions{PasswordEnv: "PROD_PW"})
	require.ErrorContains(t, err, "has no login")
	_, err = r.Resolve("sock", RefOptions{SSH: "bastion"})
	require.ErrorContains(t, err, "a socket cannot be reached through ssh")

	_, err = r.Resolve("oracle://host/db", RefOptions{})
	require.ErrorIs(t, err, ErrUnknownEngine)

	_, err = (&Resolver{}).Resolve("prod", RefOptions{})
	require.ErrorIs(t, err, ErrConnectionNotFound)
	_, err = (*Resolver)(nil).Resolve("prod", RefOptions{})
	require.ErrorIs(t, err, ErrConnectionNotFound)
	target, err := (*Resolver)(nil).Resolve("sqlite:///a.db", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, "/a.db", target.Address.Path)
}

func TestResolve_URL(t *testing.T) {
	t.Parallel()
	r := testResolver()
	tests := []struct {
		ref  string
		opts RefOptions
		want engine.Target
	}{
		{
			ref: "mariadb://app@db1:3306/shop",
			want: engine.Target{
				Kind: engine.MariaDB, Address: engine.Address{Host: "db1", Port: 3306}, User: "app", Database: "shop",
			},
		},
		{
			ref:  "postgres://app@localhost/shop",
			opts: RefOptions{SSH: "deploy@bastion.example.com:2222", PasswordEnv: "PROD_PW"},
			want: engine.Target{
				Kind: engine.PostgreSQL, Address: engine.Address{Host: "localhost"}, User: "app", Database: "shop",
				Credential: engine.Password{Value: "s3cret"},
				Via:        engine.SSHRoute{Host: "bastion.example.com", Port: 2222, User: "deploy", Client: engine.SSHAuto},
			},
		},
		{
			ref:  "postgresql:///shop",
			want: engine.Target{Kind: engine.PostgreSQL, Address: engine.Address{Host: "localhost"}, Database: "shop"},
		},
		{
			ref:  "sqlite:///var/data/app.db",
			want: engine.Target{Kind: engine.SQLite, Address: engine.Address{Path: "/var/data/app.db"}},
		},
		{
			ref:  "sqlite:data/app.db",
			want: engine.Target{Kind: engine.SQLite, Address: engine.Address{Path: "/work/project/data/app.db"}},
		},
		{
			ref:  "sqlite://data/app.db",
			want: engine.Target{Kind: engine.SQLite, Address: engine.Address{Path: "/work/project/data/app.db"}},
		},
		{
			ref:  "sqlite:~/app.db",
			want: engine.Target{Kind: engine.SQLite, Address: engine.Address{Path: "/home/me/app.db"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			t.Parallel()
			target, err := r.Resolve(tt.ref, tt.opts)
			require.NoError(t, err)
			require.Equal(t, tt.want, target)
			require.Empty(t, target.Name, "a target given as a URL has no name")
		})
	}
}

// A URL never carries a password, and no error ever shows one.
func TestResolve_URLNeverCarriesAPassword(t *testing.T) {
	t.Parallel()
	r := testResolver()
	for _, ref := range []string{
		"mariadb://app:hunter2@db1:3306/shop",
		"mariadb://app:hunter2@db1:notaport/shop",
		"mariadb://app:hunter2@db1:3306/shop?tls=skip",
		"postgres://app:hunter2@[::1/shop",
		"oracle://app:hunter2@db/x",
	} {
		_, err := r.Resolve(ref, RefOptions{})
		require.Error(t, err, ref)
		require.NotContains(t, err.Error(), "hunter2", ref)
	}
	_, err := r.Resolve("mariadb://app:hunter2@db1/shop", RefOptions{})
	require.ErrorContains(t, err, "holds a password")
	_, err = r.Resolve("mariadb://db1/shop?tls=skip", RefOptions{})
	require.ErrorContains(t, err, "takes no parameters")
	_, err = r.Resolve("sqlite:", RefOptions{})
	require.ErrorContains(t, err, "needs the path")
	_, err = r.Resolve("mysql://db1/shop", RefOptions{})
	require.ErrorIs(t, err, ErrUnknownEngine)
}

func TestResolve_ConnectionGivenAsAURL(t *testing.T) {
	t.Parallel()
	r := &Resolver{
		Getenv: func(string) string { return "pw" },
		Root:   "/work",
		Config: &Config{Connections: map[string]*ConnectionConfig{
			"dev":  {URL: ptr("mariadb://app@dev-db:3310"), PasswordEnv: ptr("DEV_PW"), ReadOnly: ptr(true)},
			"lite": {URL: ptr("sqlite:data/app.db")},
		}},
	}
	target, err := r.Resolve("dev:shop", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, engine.Target{
		Name: "dev", Kind: engine.MariaDB, Address: engine.Address{Host: "dev-db", Port: 3310}, User: "app",
		Database: "shop", Credential: engine.Password{Value: "pw"}, Policy: engine.Policy{ReadOnly: true},
	}, target)

	target, err = r.Resolve("lite", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, "/work/data/app.db", target.Address.Path)
}

func TestResolve_ServersAndTheirDatabases(t *testing.T) {
	t.Parallel()
	r := &Resolver{Config: &Config{Connections: map[string]*ConnectionConfig{
		"dev":  {URL: ptr("mariadb://app@dev-db")},
		"test": {URL: ptr("mariadb://app@test-db"), Databases: []string{"shop", "app_*"}},
		"prod": {URL: ptr("mariadb://app@prod-db/shop"), Databases: []string{"shop"}},
		"odd":  {URL: ptr("mariadb://app@db/other"), Databases: []string{"shop"}},
	}}}

	// A connection without a database is a server.
	target, err := r.Resolve("dev", RefOptions{})
	require.NoError(t, err)
	require.Empty(t, target.Database)
	target, err = r.Resolve("dev:anything", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, "anything", target.Database)

	target, err = r.Resolve("test:app_v2", RefOptions{})
	require.NoError(t, err)
	require.Equal(t, engine.Policy{Databases: []string{"shop", "app_*"}}, target.Policy)
	_, err = r.Resolve("test:mysql", RefOptions{})
	require.ErrorIs(t, err, ErrDatabaseNotAllowed)
	require.ErrorContains(t, err, "test: database not allowed: mysql is not one it may use (databases: shop, app_*)")
	_, err = r.Resolve("prod:other", RefOptions{})
	require.ErrorIs(t, err, ErrDatabaseNotAllowed)

	_, err = r.Resolve("odd", RefOptions{})
	require.ErrorContains(t, err, "other is not one of its databases")

	// The policy the target carries is a copy.
	target.Policy.Databases[0] = "changed"
	require.Equal(t, "shop", r.Config.Connections["test"].Databases[0])
}

// Resolving never runs a program or asks the agent: it says where the
// password comes from, and the Connector fetches it when it connects.
func TestResolve_Credentials(t *testing.T) {
	t.Parallel()
	r := &Resolver{
		Getenv: func(key string) string { return map[string]string{"PW": "from-env"}[key] },
		Config: &Config{Connections: map[string]*ConnectionConfig{
			"none":    {URL: ptr("mariadb://app@db/shop")},
			"plain":   {URL: ptr("mariadb://app@db/shop"), Password: ptr("x")},
			"empty":   {URL: ptr("mariadb://app@db/shop"), Password: ptr("")},
			"env":     {URL: ptr("mariadb://app@db/shop"), PasswordEnv: ptr("PW")},
			"command": {URL: ptr("mariadb://app@db/shop"), PasswordCommand: []string{"op", "read", "op://vault/prod"}},
			"secret":  {URL: ptr("mariadb://app@db/shop"), Secret: ptr("prod")},
		}},
	}
	for name, want := range map[string]engine.Credential{
		"none":    nil,
		"plain":   engine.Password{Value: "x"},
		"empty":   engine.Password{},
		"env":     engine.Password{Value: "from-env"},
		"command": engine.Command{Argv: []string{"op", "read", "op://vault/prod"}},
		"secret":  engine.Secret{Entry: "prod"},
	} {
		target, err := r.Resolve(name, RefOptions{})
		require.NoError(t, err, name)
		require.Equal(t, want, target.Credential, name)
	}

	// A password env given for the reference wins over the connection's.
	target, err := r.Resolve("secret", RefOptions{PasswordEnv: "PW"})
	require.NoError(t, err)
	require.Equal(t, engine.Password{Value: "from-env"}, target.Credential)
	_, err = r.Resolve("secret", RefOptions{PasswordEnv: "NOPE"})
	require.ErrorIs(t, err, ErrPasswordEnvUnset)

	// The command's arguments are a copy.
	target, err = r.Resolve("command", RefOptions{})
	require.NoError(t, err)
	target.Credential.(engine.Command).Argv[0] = "changed"
	require.Equal(t, "op", r.Config.Connections["command"].PasswordCommand[0])

	// No environment is an empty one.
	_, err = (&Resolver{Config: r.Config}).Resolve("env", RefOptions{})
	require.ErrorIs(t, err, ErrPasswordEnvUnset)
}

func TestResolve_TargetNeverShowsThePassword(t *testing.T) {
	t.Parallel()
	target, err := testResolver().Resolve("prod", RefOptions{})
	require.NoError(t, err)
	require.NotContains(t, fmt.Sprintf("%+v %#v", target, target), "s3cret")
}

// A connection that is not complete is refused, however the configuration
// was made.
func TestResolve_RefusesAnInvalidConnection(t *testing.T) {
	t.Parallel()
	r := &Resolver{Config: &Config{Connections: map[string]*ConnectionConfig{
		"two":   {URL: ptr("mariadb://app@db/shop"), Password: ptr("x"), PasswordEnv: ptr("PW")},
		"mixed": {URL: ptr("mariadb://db/shop"), Host: ptr("other")},
	}}}
	_, err := r.Resolve("two", RefOptions{})
	require.ErrorContains(t, err, "the password is given more than one way (password, password_env)")
	var cfgErr *Error
	require.True(t, errors.As(err, &cfgErr))
	_, err = r.Resolve("mixed", RefOptions{})
	require.ErrorContains(t, err, "url: cannot be combined with host")
}

func TestResolver_Names(t *testing.T) {
	t.Parallel()
	require.Equal(t, []string{"bad", "behind", "lite", "prod", "sock", "unset"}, testResolver().Names())
	require.Nil(t, (&Resolver{}).Names())
	require.Nil(t, (*Resolver)(nil).Names())
}

func TestParseSSHRef(t *testing.T) {
	t.Parallel()
	route, err := ParseSSHRef("bastion")
	require.NoError(t, err)
	require.Equal(t, engine.SSHRoute{Host: "bastion", Client: engine.SSHAuto}, route)

	route, err = ParseSSHRef("deploy@10.0.0.5:2222")
	require.NoError(t, err)
	require.Equal(t, engine.SSHRoute{Host: "10.0.0.5", Port: 2222, User: "deploy", Client: engine.SSHAuto}, route)

	for _, bad := range []string{"", "user@", "host:notaport", "host:0", "-oProxyCommand=x", "-u@host"} {
		_, err := ParseSSHRef(bad)
		require.Error(t, err, bad)
	}
}

func TestDrivePath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ path, goos, want string }{
		{"/C:/data/app.db", "windows", "C:/data/app.db"},
		{"/d:/app.db", "windows", "d:/app.db"},
		{"/data/app.db", "windows", "/data/app.db"},
		{"/1:/app.db", "windows", "/1:/app.db"},
		{"/C:/data/app.db", "linux", "/C:/data/app.db"},
		{"/C", "windows", "/C"},
	} {
		require.Equal(t, tc.want, drivePath(tc.path, tc.goos), "%s on %s", tc.path, tc.goos)
	}
}

func TestIsURL(t *testing.T) {
	t.Parallel()
	for ref, want := range map[string]bool{
		"prod": false, "prod:shop": false, ":shop": false, "": false,
		"mariadb://db": true, "sqlite:app.db": true, "postgres://x": true,
	} {
		require.Equal(t, want, IsURL(ref), ref)
	}
}

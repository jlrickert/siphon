package config

import (
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func kind(k engine.Kind) *engine.Kind { return &k }

func TestMergeConnections(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		base    map[string]*ConnectionConfig
		overlay map[string]*ConnectionConfig
		check   func(t *testing.T, result map[string]*ConnectionConfig)
	}{
		{
			name: "both nil",
			check: func(t *testing.T, result map[string]*ConnectionConfig) {
				require.Nil(t, result)
			},
		},
		{
			name:    "overlay adds new key",
			base:    map[string]*ConnectionConfig{"existing": {Engine: kind(engine.MariaDB)}},
			overlay: map[string]*ConnectionConfig{"new": {Engine: kind(engine.PostgreSQL), Host: ptr("newhost")}},
			check: func(t *testing.T, result map[string]*ConnectionConfig) {
				require.Len(t, result, 2)
				require.Equal(t, "newhost", *result["new"].Host)
			},
		},
		{
			name: "overlay overrides single field preserving others",
			base: map[string]*ConnectionConfig{"mydb": {
				Engine: kind(engine.MariaDB), Host: ptr("localhost"), Port: ptr(3306),
				User: ptr("admin"), Password: ptr("secret"), Database: ptr("production"),
			}},
			overlay: map[string]*ConnectionConfig{"mydb": {Database: ptr("staging")}},
			check: func(t *testing.T, result map[string]*ConnectionConfig) {
				conn := result["mydb"]
				require.Equal(t, engine.MariaDB, *conn.Engine)
				require.Equal(t, "localhost", *conn.Host)
				require.Equal(t, 3306, *conn.Port)
				require.Equal(t, "admin", *conn.User)
				require.Equal(t, "secret", *conn.Password)
				require.Equal(t, "staging", *conn.Database)
			},
		},
		{
			name:    "overlay with nil fields preserves base",
			base:    map[string]*ConnectionConfig{"mydb": {Engine: kind(engine.MariaDB), Host: ptr("localhost"), Port: ptr(3306)}},
			overlay: map[string]*ConnectionConfig{"mydb": {}},
			check: func(t *testing.T, result map[string]*ConnectionConfig) {
				conn := result["mydb"]
				require.Equal(t, engine.MariaDB, *conn.Engine)
				require.Equal(t, "localhost", *conn.Host)
				require.Equal(t, 3306, *conn.Port)
			},
		},
		{
			name:    "nil overlay value preserves base entry",
			base:    map[string]*ConnectionConfig{"mydb": {Engine: kind(engine.MariaDB), Host: ptr("localhost")}},
			overlay: map[string]*ConnectionConfig{"mydb": nil},
			check: func(t *testing.T, result map[string]*ConnectionConfig) {
				require.Equal(t, "localhost", *result["mydb"].Host)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.check(t, mergeEntries(tt.base, tt.overlay, mergeConnection))
		})
	}
}

// The password is one setting given one of four ways: a tier that gives it
// replaces what a tier below gave, whichever way that was.
func TestMergeConnection_PasswordIsOneUnit(t *testing.T) {
	t.Parallel()
	base := &ConnectionConfig{URL: ptr("mariadb://app@db/shop"), PasswordEnv: ptr("PROD_PW")}
	for name, overlay := range map[string]*ConnectionConfig{
		"secret":           {Secret: ptr("prod")},
		"password":         {Password: ptr("x")},
		"password_command": {PasswordCommand: []string{"pass", "prod"}},
	} {
		merged := mergeConnection(base, overlay)
		require.Equal(t, []string{name}, merged.passwordForms(), name)
		require.Empty(t, merged.problems("prod", true), name)
	}
	// A tier that says nothing of the password keeps the one below.
	merged := mergeConnection(base, &ConnectionConfig{ReadOnly: ptr(true)})
	require.Equal(t, "PROD_PW", *merged.PasswordEnv)
	require.Equal(t, "PROD_PW", *base.PasswordEnv)
}

func TestMergeConnection_AddressAsAURLIsOneUnit(t *testing.T) {
	t.Parallel()
	fields := &ConnectionConfig{Engine: kind(engine.MariaDB), Host: ptr("db"), Port: ptr(3306), User: ptr("app"), Database: ptr("shop")}

	// A url replaces every field below it.
	merged := mergeConnection(fields, &ConnectionConfig{URL: ptr("postgres://pg/shop")})
	require.Equal(t, "postgres://pg/shop", *merged.URL)
	require.Empty(t, merged.addressFields())
	require.Empty(t, merged.problems("c", true))

	// Fields over a url are merged over what the url says.
	url := &ConnectionConfig{URL: ptr("mariadb://app@db:3310/shop")}
	merged = mergeConnection(url, &ConnectionConfig{Database: ptr("staging")})
	require.Nil(t, merged.URL)
	require.Equal(t, ConnectionConfig{
		Engine: kind(engine.MariaDB), Host: ptr("db"), Port: ptr(3310), User: ptr("app"), Database: ptr("staging"),
	}, *merged)
	require.Equal(t, "mariadb://app@db:3310/shop", *url.URL, "the base is not changed")
}

func TestMergeConnection_WhereTheDatabaseIsIsOneUnit(t *testing.T) {
	t.Parallel()
	host := &ConnectionConfig{Engine: kind(engine.MariaDB), Host: ptr("db"), Port: ptr(3306)}

	merged := mergeConnection(host, &ConnectionConfig{Socket: ptr("/run/mysqld.sock")})
	require.Nil(t, merged.Host)
	require.Nil(t, merged.Port)
	require.Equal(t, "/run/mysqld.sock", *merged.Socket)
	require.Empty(t, merged.problems("c", true))

	back := mergeConnection(merged, &ConnectionConfig{Host: ptr("other")})
	require.Nil(t, back.Socket)
	require.Equal(t, "other", *back.Host)

	// A port alone keeps the host.
	merged = mergeConnection(host, &ConnectionConfig{Port: ptr(3307)})
	require.Equal(t, "db", *merged.Host)
	require.Equal(t, 3307, *merged.Port)
}

func TestMergeConnection_SSHAndTools(t *testing.T) {
	t.Parallel()
	base := map[string]*ConnectionConfig{
		"prod": {
			Engine: kind(engine.MariaDB),
			SSH:    &SSHConfig{Host: ptr("bastion"), Port: ptr(2222), User: ptr("deploy")},
			Tools:  map[string]string{"mariadb-dump": "/opt/a/mariadb-dump"},
		},
	}
	overlay := map[string]*ConnectionConfig{
		"prod": {
			ReadOnly: ptr(true),
			SSH:      &SSHConfig{User: ptr("other"), Client: ptr("builtin")},
			Tools:    map[string]string{"mariadb": "/opt/a/mariadb"},
		},
	}

	conn := mergeEntries(base, overlay, mergeConnection)["prod"]
	require.True(t, *conn.ReadOnly)
	require.Equal(t, "bastion", *conn.SSH.Host)
	require.Equal(t, 2222, *conn.SSH.Port)
	require.Equal(t, "other", *conn.SSH.User)
	require.Equal(t, "builtin", *conn.SSH.Client)
	require.Nil(t, base["prod"].SSH.Client)
	require.Equal(t, map[string]string{"mariadb-dump": "/opt/a/mariadb-dump", "mariadb": "/opt/a/mariadb"}, conn.Tools)
	// The base entry is not changed by the merge.
	require.Equal(t, "deploy", *base["prod"].SSH.User)
	require.Len(t, base["prod"].Tools, 1)
}

func TestMergeConfig_DeepMerge(t *testing.T) {
	t.Parallel()
	user := &Config{
		DefaultConnection: ptr("prod"),
		BackupDir:         ptr("/backups/nightly"),
		Connections: map[string]*ConnectionConfig{
			"prod": {Engine: kind(engine.MariaDB), Host: ptr("db.example.com"), Port: ptr(3306), User: ptr("admin"), Database: ptr("myapp")},
		},
		TableGroups: map[string]*TableGroup{
			"core": {Tables: []string{"users", "orders"}, Exclude: []string{"orders"}},
		},
	}
	project := &Config{
		BackupDir:   ptr("/backups/hourly"),
		Connections: map[string]*ConnectionConfig{"prod": {Database: ptr("myapp_staging")}},
		TableGroups: map[string]*TableGroup{"core": {Tables: []string{"users", "orders", "products"}}},
	}

	merged := MergeConfig(user, project)
	require.Equal(t, "prod", *merged.DefaultConnection)
	require.Equal(t, "/backups/hourly", *merged.BackupDir)

	conn := merged.Connections["prod"]
	require.Equal(t, engine.MariaDB, *conn.Engine)
	require.Equal(t, "db.example.com", *conn.Host)
	require.Equal(t, 3306, *conn.Port)
	require.Equal(t, "admin", *conn.User)
	require.Equal(t, "myapp_staging", *conn.Database)
	require.Equal(t, "myapp", *user.Connections["prod"].Database)

	// Table groups are replaced whole, not merged field by field.
	tg := merged.TableGroups["core"]
	require.Equal(t, []string{"users", "orders", "products"}, tg.Tables)
	require.Empty(t, tg.Exclude)
}

func TestMergeConfig_TransferProfilesAreReplacedPerKey(t *testing.T) {
	t.Parallel()
	parse := func(data string) *Config {
		cfg, err := ParseConfig([]byte(data))
		require.NoError(t, err)
		return cfg
	}
	base := parse("transfers:\n  nightly: {from: prod, to: staging, tables: [orders]}\n  weekly: {from: prod, to: archive}\n")
	overlay := parse("transfers:\n  nightly: {from: prod, to: dev}\n")

	merged := MergeConfig(base, overlay)
	var got map[string]any
	require.NoError(t, merged.Transfers["nightly"].Node.Decode(&got))
	require.Equal(t, map[string]any{"from": "prod", "to": "dev"}, got)
	require.Same(t, base.Transfers["weekly"], merged.Transfers["weekly"])
}

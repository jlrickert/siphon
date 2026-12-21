package secret_test

import (
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/secret"
	"github.com/stretchr/testify/require"
)

func prodTarget() engine.Target {
	return engine.Target{
		Name: "prod", Kind: engine.MariaDB,
		Address:  engine.Address{Host: "db.example", Port: 3306},
		User:     "app",
		Database: "shop",
		Via:      engine.SSHRoute{Host: "bastion", Port: 22, User: "deploy", IdentityFile: "~/.ssh/id", Client: engine.SSHBuiltin},
	}
}

func TestBindingFor(t *testing.T) {
	t.Parallel()
	b, err := secret.BindingFor(prodTarget())
	require.NoError(t, err)
	require.Equal(t, prodBinding, b)
	require.Equal(t, "mariadb app@db.example:3306 through SSH deploy@bastion:22", b.String())

	sqlite := engine.Target{Kind: engine.SQLite, Address: engine.Address{Path: "/data/app.db"}}
	_, err = secret.BindingFor(sqlite)
	require.ErrorContains(t, err, "takes no password")

	noPort := prodTarget()
	noPort.Address.Port = 0
	_, err = secret.BindingFor(noPort)
	require.ErrorContains(t, err, "port")

	_, err = secret.BindingFor(engine.Target{Kind: "oracle", Address: engine.Address{Host: "h", Port: 1}, User: "u"})
	require.ErrorContains(t, err, "not an engine")

	sock := engine.Target{Kind: engine.MariaDB, Address: engine.Address{Socket: "/run/mysqld/mysqld.sock"}, User: "root"}
	b, err = secret.BindingFor(sock)
	require.NoError(t, err)
	require.True(t, b.Matches(sock))
	require.Equal(t, "mariadb root@/run/mysqld/mysqld.sock", b.String())
}

func TestBinding_Validate(t *testing.T) {
	t.Parallel()
	for name, b := range map[string]secret.Binding{
		"sqlite":             {Kind: engine.SQLite, Host: "h", Port: 1, User: "u"},
		"no kind":            {Host: "h", Port: 1, User: "u"},
		"no user":            {Kind: engine.MariaDB, Host: "h", Port: 1},
		"no address":         {Kind: engine.MariaDB, User: "u"},
		"host and socket":    {Kind: engine.MariaDB, Host: "h", Port: 1, Socket: "/s", User: "u"},
		"no port":            {Kind: engine.MariaDB, Host: "h", User: "u"},
		"port too big":       {Kind: engine.MariaDB, Host: "h", Port: 70000, User: "u"},
		"socket through ssh": {Kind: engine.MariaDB, Socket: "/s", User: "u", SSH: secret.Route{Host: "b"}},
		"ssh without host":   {Kind: engine.MariaDB, Host: "h", Port: 1, User: "u", SSH: secret.Route{User: "deploy"}},
		"ssh host option":    {Kind: engine.MariaDB, Host: "h", Port: 1, User: "u", SSH: secret.Route{Host: "-oProxyCommand=x"}},
		"host option":        {Kind: engine.MariaDB, Host: "-h", Port: 1, User: "u"},
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, b.Validate())
		})
	}
	require.NoError(t, prodBinding.Validate())
	require.NoError(t, devBinding.Validate())
}

// Every part of the address is part of the binding; the database, the
// connection's name and how SSH is carried are not.
func TestBinding_Matches(t *testing.T) {
	t.Parallel()
	require.True(t, prodBinding.Matches(prodTarget()))

	same := prodTarget()
	same.Name, same.Database = "other-name", "other_db"
	same.Via.IdentityFile, same.Via.Client = "", engine.SSHProgram
	require.True(t, prodBinding.Matches(same))

	for name, change := range map[string]func(*engine.Target){
		"kind":          func(t *engine.Target) { t.Kind = engine.PostgreSQL },
		"host":          func(t *engine.Target) { t.Address.Host = "evil.example" },
		"port":          func(t *engine.Target) { t.Address.Port = 3307 },
		"port left out": func(t *engine.Target) { t.Address.Port = 0 },
		"user":          func(t *engine.Target) { t.User = "root" },
		"ssh host":      func(t *engine.Target) { t.Via.Host = "elsewhere" },
		"ssh port":      func(t *engine.Target) { t.Via.Port = 2222 },
		"ssh user":      func(t *engine.Target) { t.Via.User = "root" },
		"ssh config":    func(t *engine.Target) { t.Via.ConfigFile = "/tmp/evil_config" },
		"direct":        func(t *engine.Target) { t.Via = engine.SSHRoute{} },
		"socket":        func(t *engine.Target) { t.Address = engine.Address{Socket: "/s"} },
		"file":          func(t *engine.Target) { t.Address.Path = "/x.db" },
	} {
		t.Run(name, func(t *testing.T) {
			target := prodTarget()
			change(&target)
			require.False(t, prodBinding.Matches(target))
		})
	}

	// A binding without SSH matches only a target reached directly.
	direct := engine.Target{Kind: engine.PostgreSQL, Address: engine.Address{Host: "localhost", Port: 5432}, User: "dev"}
	require.True(t, devBinding.Matches(direct))
	direct.Via = engine.SSHRoute{Host: "bastion"}
	require.False(t, devBinding.Matches(direct))
}

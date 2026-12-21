package mariadb

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

// testLink is a link whose dialer records each call and refuses it.
type testLink struct {
	login engine.Login
	mu    sync.Mutex
	dials int
}

func (l *testLink) Dial(context.Context) (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dials++
	return nil, errors.New("dialed and refused")
}
func (l *testLink) Login() engine.Login      { return l.login }
func (l *testLink) Tools() engine.ToolAccess { return engine.ToolAccess{} }
func (l *testLink) Diagnostic() string       { return "" }
func (l *testLink) Close() error             { return nil }

func TestOpen_DialsThroughTheLink(t *testing.T) {
	t.Parallel()
	link := &testLink{login: engine.Login{User: "app", Password: "pw"}}
	session, err := New().Open(context.Background(), link, "shop")
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	require.ErrorContains(t, session.Ping(context.Background()), "dialed and refused")
	link.mu.Lock()
	defer link.mu.Unlock()
	require.Positive(t, link.dials)
}

func TestDriverConfig(t *testing.T) {
	t.Parallel()
	cfg := driverConfig(&testLink{login: engine.Login{User: "app", Password: "pw"}}, "shop")
	require.Equal(t, "app", cfg.User)
	require.Equal(t, "pw", cfg.Passwd)
	require.Equal(t, "shop", cfg.DBName)
	require.Nil(t, cfg.TLS, "no TLS over a link's dialer")
	require.Empty(t, cfg.TLSConfig)
	require.NotNil(t, cfg.DialFunc)

	// An agent session: any user, no password, even one the link carries.
	cfg = driverConfig(&testLink{login: engine.Login{User: "whoever", Password: "stray", Preauthenticated: true}}, "")
	require.Equal(t, "whoever", cfg.User)
	require.Empty(t, cfg.Passwd)
	require.Empty(t, cfg.DBName)
	require.Nil(t, cfg.TLS)
}

func TestEngine(t *testing.T) {
	t.Parallel()
	e := New()
	require.Equal(t, engine.MariaDB, e.Kind())
	require.Equal(t, engine.Caps{
		Servers: true, Network: true, DefaultPort: 3306, Snapshot: true, Lock: true,
		ParallelData: true, CreateDatabase: true, Definers: true,
	}, e.Caps())
	require.Empty(t, e.ToolSocket(3306))
	require.Equal(t, []string{"mysqldump"}, e.ToolAliases(DumpTool))
	require.Equal(t, []string{"mysql"}, e.ToolAliases(LoadTool))
	require.Nil(t, e.ToolAliases("psql"))
	require.IsType(t, Planner{}, e.Planner())
}

func TestText(t *testing.T) {
	t.Parallel()
	require.Equal(t, engine.NullText, text(nil))
	require.Equal(t, "abc", text([]byte("abc")))
	require.Equal(t, "12", text(int64(12)))
	require.Equal(t, "1.5", text(1.5))
}

func TestQuoting(t *testing.T) {
	t.Parallel()
	require.Equal(t, "`odd name-with spaces`", quoteIdent("odd name-with spaces"))
	require.Equal(t, "`back``tick`", quoteIdent("back`tick"))
	require.Equal(t, `'it''s \\ here'`, quoteString(`it's \ here`))
}

func TestIsInteger(t *testing.T) {
	t.Parallel()
	for _, typ := range []string{"int(11)", "INT", "bigint(20) unsigned", "smallint(6)", "tinyint(1)", "mediumint(9)", "integer"} {
		require.True(t, isInteger(typ), typ)
	}
	for _, typ := range []string{"varchar(10)", "datetime", "decimal(10,2)", "point", "interval", ""} {
		require.False(t, isInteger(typ), typ)
	}
}

func TestCallsOf(t *testing.T) {
	t.Parallel()
	definitions := map[string]string{
		"customer_spending": "select `c`.`id` AS `customer_id`,`shop`.`customer_spend`(`c`.`id`) AS `spend` from `shop`.`customers` `c`",
		"order_totals":      "select `o`.`id` AS `order_id`,sum(`i`.`quantity`) AS `total` from `shop`.`orders` `o`",
		// A column named like a function is not a call.
		"named": "select `t`.`customer_spend` AS `x` from `t`",
	}
	require.Equal(t, map[string][]string{"customer_spending": {"customer_spend"}},
		callsOf(definitions, []string{"customer_spend", "open_order_total"}))
	require.Nil(t, callsOf(definitions, []string{"nothing_calls_this"}))
}

func TestChunkKey(t *testing.T) {
	t.Parallel()
	spec := engine.Spec{Read: engine.PerTable{ChunkRows: 100}}
	key, ok := chunkKey(spec, engine.TableWork{Table: ordersTable})
	require.True(t, ok)
	require.Equal(t, "id", key)

	for name, work := range map[string]engine.TableWork{
		"few rows":      {Table: engine.Table{Object: ordersTable.Object, Rows: 100, PrimaryKey: ordersTable.PrimaryKey, Columns: ordersTable.Columns}},
		"limited":       {Table: ordersTable, Filter: engine.RowFilter{Limit: 5}},
		"composite key": {Table: engine.Table{Object: itemsTable.Object, Rows: 1000, PrimaryKey: itemsTable.PrimaryKey}},
		"text key": {Table: engine.Table{Object: engine.Object{Name: "t"}, Rows: 1000, PrimaryKey: []string{"code"},
			Columns: []engine.Column{{Name: "code", Type: "varchar(10)"}}}},
		"no key": {Table: engine.Table{Object: engine.Object{Name: "log"}, Rows: 1000}},
	} {
		_, ok := chunkKey(spec, work)
		require.False(t, ok, name)
	}
	_, ok = chunkKey(engine.Spec{}, engine.TableWork{Table: ordersTable})
	require.False(t, ok, "no chunk size")
	_, ok = chunkKey(engine.Spec{Read: engine.Snapshot{}}, engine.TableWork{Table: ordersTable})
	require.False(t, ok, "a snapshot")
}

func TestToolWarnings(t *testing.T) {
	t.Parallel()
	e := New()
	require.Empty(t, e.ToolWarnings("mariadb-dump from 13.1.2-MariaDB, client 10.20 for osx10.23 (arm64)", "11.8.10-MariaDB-ubu2404"))
	require.Empty(t, e.ToolWarnings("mysqldump  Ver 10.19 Distrib 10.11.6-MariaDB, for debian-linux-gnu", "10.11.20-MariaDB"))
	require.Empty(t, e.ToolWarnings("mysqldump  Ver 8.4.3 for macos14 on arm64 (Homebrew)", "8.0.36"))
	require.Empty(t, e.ToolWarnings("something unexpected", "8.0.36"))

	// The client's own numbering (Ver 10.19) is not the release.
	older := e.ToolWarnings("mysqldump  Ver 10.19 Distrib 10.11.6-MariaDB, for debian-linux-gnu", "11.8.10-MariaDB-ubu2404")
	require.Len(t, older, 1)
	require.Equal(t, NoticeToolOlder, older[0].Code)
	require.Equal(t, DumpTool, older[0].Subject)
	require.Contains(t, older[0].Text, "(10.11) is older than the server (11.8.10-MariaDB-ubu2404)")

	mixed := e.ToolWarnings("mysqldump  Ver 8.4.3 for macos14 on arm64 (Homebrew)", "11.8.10-MariaDB-ubu2404")
	require.Len(t, mixed, 1)
	require.Equal(t, NoticeToolOtherFamily, mixed[0].Code)
	require.Contains(t, mixed[0].Text, "from MySQL but the server is MariaDB")

	other := e.ToolWarnings("mariadb-dump from 13.1.2-MariaDB, client 10.20", "8.4.3")
	require.Len(t, other, 1)
	require.Contains(t, other[0].Text, "from MariaDB but the server is MySQL")
}

//go:build integration

package mariadb_test

import (
	"context"
	"net"
	"os/exec"
	"testing"
	"time"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/internal/enginekit"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// session opens the engine's session on t's database through the direct
// connector.
func session(t *testing.T, tg engine.Target) engine.Session {
	t.Helper()
	if tg.Address.Port == 0 {
		tg.Address.Port = mariadb.DefaultPort
	}
	link, err := connect.Direct(stacktest.Runtime(t)).Connect(stacktest.Context(t), tg, engine.Need{Database: tg.Database})
	require.NoError(t, err)
	t.Cleanup(func() { _ = link.Close() })
	s, err := mariadb.New().Open(stacktest.Context(t), link, tg.Database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSession_QueryReadOnly(t *testing.T) {
	t.Parallel()
	name := dst.Database(t, "db")
	s := session(t, dst.Target(name))
	ctx := stacktest.Context(t)

	version, err := s.Version(ctx)
	require.NoError(t, err)
	require.Contains(t, version, "MariaDB")

	// A statement that commits by itself is still refused: the session is
	// read-only, not only the transaction.
	_, err = s.Query(ctx, "CREATE TABLE refused (id INT)", engine.QueryOptions{ReadOnly: true, Write: true})
	require.Error(t, err)
	result, err := s.Query(ctx, "SELECT @@session.transaction_read_only, 1 + 1, NULL", engine.QueryOptions{ReadOnly: true})
	require.NoError(t, err)
	require.Equal(t, []string{"1", "2", engine.NullText}, result.Rows[0])

	// The connection it ran on is read-write again, whichever is reused.
	for range 3 {
		result, err = s.Query(ctx, "SELECT @@session.transaction_read_only", engine.QueryOptions{})
		require.NoError(t, err)
		require.Equal(t, "0", result.Rows[0][0])
	}
	_, err = s.Query(ctx, "CREATE TABLE allowed (id INT)", engine.QueryOptions{Write: true})
	require.NoError(t, err)
	result, err = s.Query(ctx, "INSERT INTO allowed VALUES (1), (2), (3)", engine.QueryOptions{Write: true})
	require.NoError(t, err)
	require.EqualValues(t, 3, result.Affected)

	result, err = s.Query(ctx, "SELECT id FROM allowed ORDER BY id", engine.QueryOptions{MaxRows: 2})
	require.NoError(t, err)
	require.Equal(t, [][]string{{"1"}, {"2"}}, result.Rows)
	require.True(t, result.Truncated)

	// One statement at a time.
	_, err = s.Query(ctx, "SELECT 1; SELECT 2", engine.QueryOptions{})
	require.Error(t, err)

	// Through the library, a read-only target too.
	client := newClient(t)
	readOnly := dst.Target(name)
	readOnly.Policy.ReadOnly = true
	got, err := client.Query(ctx, siphon.QueryRequest{On: readOnly, SQL: "SELECT COUNT(*) FROM allowed"})
	require.NoError(t, err)
	require.True(t, got.ReadOnly)
	require.Equal(t, "3", got.Rows[0][0])
}

// A result cut short is not read to its end, and the session goes on.
func TestSession_ReadsNoMoreThanAsked(t *testing.T) {
	t.Parallel()
	s := session(t, src.Target(src.Database(t, "db")))
	ctx, cancel := context.WithTimeout(stacktest.Context(t), 20*time.Second)
	defer cancel()
	// More than a few times: what would read the rest is a race.
	for range 50 {
		result, err := s.Query(ctx, "SELECT seq FROM seq_1_to_2000000000", engine.QueryOptions{ReadOnly: true, MaxRows: 2})
		require.NoError(t, err)
		require.True(t, result.Truncated)
		require.Len(t, result.Rows, 2)
	}
	result, err := s.Query(ctx, "SELECT @@session.transaction_read_only", engine.QueryOptions{})
	require.NoError(t, err)
	require.Equal(t, "0", result.Rows[0][0])
}

func TestOpen_AMissingDatabase(t *testing.T) {
	t.Parallel()
	target := dst.Target("t_no_such_database")
	target.Address.Port = mariadb.DefaultPort
	target.User, target.Credential = "root", engine.Password{Value: stacktest.MariaRoot}
	link, err := connect.Direct(stacktest.Runtime(t)).Connect(stacktest.Context(t), target, engine.Need{Database: target.Database})
	require.NoError(t, err)
	t.Cleanup(func() { _ = link.Close() })
	_, err = mariadb.New().Open(stacktest.Context(t), link, target.Database)
	require.ErrorIs(t, err, engine.ErrNoSuchDatabase)
}

// Two databases of one server, and one database by two names of its host.
func TestSession_SameDatabase(t *testing.T) {
	t.Parallel()
	name, other := src.Database(t, "one"), src.Database(t, "other")
	addresses, err := net.DefaultResolver.LookupHost(stacktest.Context(t), src.Host)
	require.NoError(t, err)
	byAddress := src.Target(name)
	byAddress.Address.Host = addresses[0]
	s, ctx := session(t, src.Target(name)), stacktest.Context(t)
	for _, tt := range []struct {
		target engine.Target
		same   bool
	}{{src.Target(name), true}, {byAddress, true}, {src.Target(other), false}, {dst.Target(dst.Database(t, "one")), false}} {
		same, err := s.SameDatabase(ctx, session(t, tt.target))
		require.NoError(t, err)
		require.Equal(t, tt.same, same, tt.target.Label())
	}
}

func TestSession_Facts(t *testing.T) {
	t.Parallel()
	name := src.Database(t, "src", "shop", "objects")
	stacktest.Exec(t, src.Open(t, "root", stacktest.MariaRoot, name),
		"CREATE TABLE wide (id BIGINT UNSIGNED NOT NULL PRIMARY KEY, note TEXT)",
		"INSERT INTO wide VALUES (1, 'a'), (18446744073709551615, 'b')")
	s := session(t, src.Target(name))
	ctx := stacktest.Context(t)
	inv, err := s.Inventory(ctx, engine.InventoryOptions{})
	require.NoError(t, err)
	tables := map[string]engine.Table{}
	for _, table := range inv.Tables {
		tables[table.Name] = table
	}
	require.Equal(t, []string{"id"}, tables["orders"].PrimaryKey)
	require.EqualValues(t, 400, tables["orders"].Rows)
	wide := tables["wide"]
	wide.Rows = 2

	spec := engine.Spec{
		Read:   engine.PerTable{ChunkRows: 1},
		Tables: []engine.TableWork{{Table: tables["orders"]}, {Table: wide}, {Table: tables["order_items"]}},
		Views:  inv.Views,
	}
	got, err := s.Facts(ctx, spec)
	require.NoError(t, err)
	facts := got.(mariadb.Facts)
	require.Equal(t, enginekit.KeyRange{Low: 1, High: 400}, facts.Ranges["orders"])
	require.Equal(t, enginekit.KeyRange{Low: 1, High: 1200}, facts.Ranges["order_items"])
	require.Contains(t, facts.Unsplit, "wide", "a key beyond a signed 64-bit integer")
	require.Equal(t, map[string][]string{"customer_spending": {"customer_spend"}}, facts.ViewFunctions)
	require.Empty(t, facts.TriggerTables)

	plan, err := mariadb.New().Planner().Dump(spec, facts, engine.ToolAccess{Host: src.Host, Database: name})
	require.NoError(t, err)
	codes := []string{}
	for _, n := range plan.Notices {
		codes = append(codes, n.Code)
	}
	require.ElementsMatch(t, []string{engine.NoticeNotChunked, mariadb.NoticeFunctionsMissing}, codes)

	// With routines, and rows only: no functions to look for, and the
	// tables with triggers.
	spec = engine.Spec{Content: engine.ContentDataReplace, Tables: spec.Tables, Views: inv.Views, Routines: inv.Routines}
	got, err = s.Facts(ctx, spec)
	require.NoError(t, err)
	facts = got.(mariadb.Facts)
	require.Nil(t, facts.ViewFunctions)
	require.Nil(t, facts.Ranges)
	require.Equal(t, []string{"order_items"}, facts.TriggerTables)
}

func TestSession_DatabasesAndCreate(t *testing.T) {
	t.Parallel()
	names := map[string]string{}
	for _, suffix := range []string{"latin", "uca", "bogus_collation", "bogus_charset"} {
		names[suffix] = dst.Reserve(t, suffix)
	}
	server := dst.Target("")
	s := session(t, server)
	ctx := stacktest.Context(t)

	for suffix, db := range map[string]engine.Database{
		"latin":           {Charset: "latin1", Collation: "latin1_swedish_ci"},
		"uca":             {Charset: "utf8mb4", Collation: "utf8mb4_uca1400_ai_ci"},
		"bogus_collation": {Charset: "utf8mb4", Collation: "utf8mb4_from_a_newer_server_ci"},
		"bogus_charset":   {Charset: "utf99", Collation: "utf99_bin"},
	} {
		db.Name = names[suffix]
		notices, err := s.CreateDatabase(ctx, db)
		require.NoError(t, err, suffix)
		switch suffix {
		case "bogus_collation":
			require.Len(t, notices, 1)
			require.Equal(t, engine.NoticeCollationNotKept, notices[0].Code)
		case "bogus_charset":
			require.Len(t, notices, 1)
			require.Equal(t, engine.NoticeCharsetNotKept, notices[0].Code)
		default:
			require.Empty(t, notices, suffix)
		}
	}

	databases, err := s.Databases(ctx)
	require.NoError(t, err)
	found := map[string]engine.Database{}
	for _, db := range databases {
		require.NotContains(t, []string{"mysql", "information_schema", "performance_schema", "sys"}, db.Name)
		found[db.Name] = db
	}
	require.Equal(t, "latin1_swedish_ci", found[names["latin"]].Collation)
	require.Equal(t, "utf8mb4_uca1400_ai_ci", found[names["uca"]].Collation)
	require.Equal(t, "utf8mb4", found[names["bogus_collation"]].Charset)
	require.NotEqual(t, "utf8mb4_from_a_newer_server_ci", found[names["bogus_collation"]].Collation)
	require.Contains(t, found, names["bogus_charset"])

	_, err = s.CreateDatabase(ctx, engine.Database{Name: names["latin"]})
	require.Error(t, err, "it is there already")

	require.NoError(t, s.DropDatabase(ctx, names["latin"]))
	require.Error(t, s.DropDatabase(ctx, names["latin"]), "it is gone")
	require.ErrorContains(t, s.DropDatabase(ctx, "MySQL"), "not a database to drop")
}

// A database the transfer creates keeps the source's character set.
func TestTransfer_CreatesTheDatabaseLikeTheSource(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB := src.Database(t, "src")
	stacktest.Exec(t, src.Root(t), "ALTER DATABASE "+stacktest.MariaIdent(srcDB)+" CHARACTER SET latin1 COLLATE latin1_general_ci")
	stacktest.Exec(t, src.Open(t, "root", stacktest.MariaRoot, srcDB), "CREATE TABLE t (id INT PRIMARY KEY, note VARCHAR(10))", "INSERT INTO t VALUES (1, 'é')")
	newDB := dst.Reserve(t, "new")

	result, err := stacktest.Transfer(t, client, siphon.TransferRequest{From: src.Target(srcDB),
		To: siphon.ToDatabase{Target: dst.Target(newDB), CreateDatabase: true}})
	stacktest.RequireDone(t, result, err)
	root := dst.Root(t)
	require.Equal(t, []string{"latin1 latin1_general_ci"}, stacktest.MariaColumn(t, root,
		"SELECT CONCAT(DEFAULT_CHARACTER_SET_NAME, ' ', DEFAULT_COLLATION_NAME) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", newDB))
	require.Equal(t, []string{"é"}, stacktest.MariaColumn(t, dst.Open(t, stacktest.User, stacktest.Password, newDB), "SELECT note FROM t"))
}

// The stack's dump tool is of the sources' release, so it warns about
// neither server: what it and the servers print is read as it is.
func TestCheckTool_TheStacksTool(t *testing.T) {
	t.Parallel()
	out, err := exec.CommandContext(stacktest.Context(t), mariadb.DumpTool, "--version").Output()
	require.NoError(t, err)
	for _, srv := range []stacktest.Maria{src, dst} {
		s := session(t, srv.Target(srv.Database(t, "db")))
		version, err := s.Version(stacktest.Context(t))
		require.NoError(t, err)
		require.Empty(t, mariadb.New().CheckTool(string(out), version), srv.Host)
		// The same tool a release behind is older than the source.
		if srv.Host == src.Host {
			require.NotEmpty(t, mariadb.New().CheckTool("mariadb-dump from 11.8.0-MariaDB, client 10.19", version))
		}
	}
}

//go:build integration

package mariadb_test

import (
	"os/exec"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/stretchr/testify/require"
)

// session opens the engine's session on t's database through the direct
// connector.
func session(t *testing.T, tg engine.Target) engine.Session {
	t.Helper()
	if tg.Address.Port == 0 {
		tg.Address.Port = mariadb.DefaultPort
	}
	link, err := connect.Direct(newRuntime(t), nil).Connect(testContext(t), tg, engine.Need{Database: tg.Database})
	require.NoError(t, err)
	t.Cleanup(func() { _ = link.Close() })
	s, err := mariadb.New().Open(testContext(t), link, tg.Database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.NoError(t, s.Ping(testContext(t)))
	return s
}

func TestSession_QueryReadOnly(t *testing.T) {
	t.Parallel()
	name := dstServer.database(t, "db")
	s := session(t, target(destination, name))
	ctx := testContext(t)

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
	readOnly := target(destination, name)
	readOnly.Policy.ReadOnly = true
	got, err := client.Query(ctx, siphon.QueryRequest{On: readOnly, SQL: "SELECT COUNT(*) FROM allowed"})
	require.NoError(t, err)
	require.True(t, got.ReadOnly)
	require.Equal(t, "3", got.Rows[0][0])
}

func TestSession_Facts(t *testing.T) {
	t.Parallel()
	name := srcServer.database(t, "src", "shop", "objects")
	execSQL(t, srcServer.open(t, "root", rootPassword, name),
		"CREATE TABLE wide (id BIGINT UNSIGNED NOT NULL PRIMARY KEY, note TEXT)",
		"INSERT INTO wide VALUES (1, 'a'), (18446744073709551615, 'b')")
	s := session(t, target(source, name))
	ctx := testContext(t)
	inv, err := s.Inventory(ctx)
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
	require.Equal(t, mariadb.KeyRange{Low: 1, High: 400}, facts.Ranges["orders"])
	require.Equal(t, mariadb.KeyRange{Low: 1, High: 1200}, facts.Ranges["order_items"])
	require.Contains(t, facts.Unsplit, "wide", "a key beyond a signed 64-bit integer")
	require.Equal(t, map[string][]string{"customer_spending": {"customer_spend"}}, facts.ViewFunctions)
	require.Empty(t, facts.TriggerTables)

	plan, err := mariadb.New().Planner().Dump(spec, facts, engine.ToolAccess{Host: source, Database: name})
	require.NoError(t, err)
	codes := []string{}
	for _, n := range plan.Notices {
		codes = append(codes, n.Code)
	}
	require.ElementsMatch(t, []string{mariadb.NoticeNotChunked, mariadb.NoticeFunctionsMissing}, codes)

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
		names[suffix] = conformance.Name(t, suffix)
		dstServer.grant(t, names[suffix])
	}
	server := target(destination, "")
	s := session(t, server)
	ctx := testContext(t)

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
			require.Equal(t, mariadb.NoticeCollationNotKept, notices[0].Code)
		case "bogus_charset":
			require.Len(t, notices, 1)
			require.Equal(t, mariadb.NoticeCharsetNotKept, notices[0].Code)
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
	srcDB := srcServer.database(t, "src")
	execSQL(t, srcServer.root(t), "ALTER DATABASE "+ident(srcDB)+" CHARACTER SET latin1 COLLATE latin1_general_ci")
	execSQL(t, srcServer.open(t, "root", rootPassword, srcDB), "CREATE TABLE t (id INT PRIMARY KEY, note VARCHAR(10))", "INSERT INTO t VALUES (1, 'é')")
	newDB := conformance.Name(t, "new")
	dstServer.grant(t, newDB)

	result, err := transfer(t, client, siphon.TransferRequest{From: target(source, srcDB),
		To: siphon.ToDatabase{Target: target(destination, newDB), CreateDatabase: true}})
	requireDone(t, result, err)
	root := dstServer.root(t)
	require.Equal(t, []string{"latin1 latin1_general_ci"}, column(t, root,
		"SELECT CONCAT(DEFAULT_CHARACTER_SET_NAME, ' ', DEFAULT_COLLATION_NAME) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?", newDB))
	require.Equal(t, []string{"é"}, column(t, dstServer.open(t, stackUser, stackPassword, newDB), "SELECT note FROM t"))
}

// The stack's dump tool is of the sources' release, so it warns about
// neither server: what it and the servers print is read as it is.
func TestToolWarnings_TheStacksTool(t *testing.T) {
	t.Parallel()
	out, err := exec.CommandContext(testContext(t), mariadb.DumpTool, "--version").Output()
	require.NoError(t, err)
	for _, srv := range []server{srcServer, dstServer} {
		s := session(t, target(srv.host, srv.database(t, "db")))
		version, err := s.Version(testContext(t))
		require.NoError(t, err)
		require.Empty(t, mariadb.New().ToolWarnings(string(out), version), srv.host)
		// The same tool a release behind is older than the source.
		if srv.host == source {
			require.NotEmpty(t, mariadb.New().ToolWarnings("mariadb-dump from 11.8.0-MariaDB, client 10.19", version))
		}
	}
}

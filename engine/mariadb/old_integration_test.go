//go:build integration

package mariadb_test

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/stretchr/testify/require"
)

// These tests move from a server long out of support onto a newer one, which
// is when routines, triggers, events and views are most often lost.

var old, logging = stacktest.MariaOld, stacktest.MariaLogging

// oldTarget is a database of a server as a user of the test's own, with
// privileges on it.
func oldTarget(t *testing.T, on stacktest.Maria, database, user string, grants ...string) engine.Target {
	t.Helper()
	root := on.Root(t)
	name := "'" + user + "'@'%'"
	stacktest.Exec(t, root, "CREATE OR REPLACE USER "+name+" IDENTIFIED BY '"+stacktest.Password+"'")
	t.Cleanup(func() { _, _ = root.Exec("DROP USER IF EXISTS " + name) })
	for _, grant := range grants {
		stacktest.Exec(t, root, "GRANT "+grant+" TO "+name)
	}
	target := on.Target(database)
	target.User = user
	return target
}

// named are the routines, triggers, events and views of a database.
func named(t *testing.T, on stacktest.Maria, database string) []string {
	t.Helper()
	var names []string
	for name := range definitions(t, on.Open(t, "root", stacktest.MariaRoot, database), database) {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func notice(t *testing.T, notices []engine.Notice, code string) engine.Notice {
	t.Helper()
	i := slices.IndexFunc(notices, func(n engine.Notice) bool { return n.Code == code })
	require.GreaterOrEqual(t, i, 0, "no notice %s in %v", code, notices)
	return notices[i]
}

// oldFixture has one of each thing that has code.
func oldFixture(t *testing.T, on *sql.DB) {
	t.Helper()
	stacktest.Exec(t, on,
		"CREATE TABLE orders (id INT PRIMARY KEY, name VARCHAR(50))", "INSERT INTO orders VALUES (1, 'Ada'), (2, 'bob')",
		"CREATE TABLE log (id INT PRIMARY KEY AUTO_INCREMENT, msg VARCHAR(50))",
		"CREATE PROCEDURE add_log(m VARCHAR(50)) BEGIN INSERT INTO log (msg) VALUES (m); END",
		"CREATE FUNCTION twice(n INT) RETURNS INT DETERMINISTIC BEGIN RETURN n * 2; END",
		"CREATE TRIGGER orders_ai AFTER INSERT ON orders FOR EACH ROW CALL add_log(NEW.name)",
		"CREATE EVENT nightly ON SCHEDULE EVERY 1 DAY DO BEGIN DELETE FROM log WHERE id < 0; END",
		"CREATE VIEW doubled AS SELECT id, twice(id) AS n FROM orders")
}

func TestTransfer_FromAnOldServer(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB, dstDB := old.Database(t, "src", "app"), dst.Database(t, "dst")
	// The user made none of what moves, and may read all of it.
	from := oldTarget(t, old, srcDB, "old_reader", "SELECT, SHOW VIEW, TRIGGER, EVENT, LOCK TABLES, EXECUTE ON "+stacktest.MariaIdent(srcDB)+".*", "SELECT ON mysql.proc")
	result := transfer(t, client, siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: dst.Target(dstDB)}, Jobs: 4})
	for _, code := range []string{siphon.NoticeUnseen, mariadb.NoticeWillNotLoad, mariadb.NoticeBinaryLog, siphon.NoticeBrokenViews} {
		require.NotContains(t, stacktest.Codes(result.Notices), code)
	}
	require.Equal(t, named(t, old, srcDB), named(t, dst, dstDB))
	db := dst.Open(t, stacktest.User, stacktest.Password, dstDB)
	before := queryInt(t, db, "SELECT COUNT(*) FROM audit_log")
	stacktest.Exec(t, db, "CALL publish_article(3)", "UPDATE articles SET title = 'A new title' WHERE id = 4")
	require.Equal(t, before+2, queryInt(t, db, "SELECT COUNT(*) FROM audit_log"))
	require.EqualValues(t, 12, queryInt(t, db, "SELECT COUNT(*) FROM author_stats"))
}

// A routine made with ANSI_QUOTES has its definer in double quotes.
func TestTransfer_AnsiQuotesAndTheirDefiner(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB, dstDB := old.Database(t, "src"), dst.Database(t, "dst")
	db := old.Open(t, "root", stacktest.MariaRoot, srcDB)
	db.SetMaxOpenConns(1)
	stacktest.Exec(t, db, "CREATE TABLE orders (name VARCHAR(50))", "INSERT INTO orders VALUES ('Ada')", "SET sql_mode = 'ANSI_QUOTES,PIPES_AS_CONCAT'",
		`CREATE DEFINER = "gone"@"10.0.0.%" PROCEDURE "ansi"() BEGIN SELECT "name" || '!' AS v FROM "orders"; END`)
	transfer(t, client, siphon.TransferRequest{From: readAll(t, srcDB, "ansi_reader"), To: siphon.ToDatabase{Target: dst.Target(dstDB)}})
	root := dst.Open(t, "root", stacktest.MariaRoot, dstDB)
	require.Zero(t, definersNotSiphon(t, root, dstDB))
	require.Equal(t, []string{"Ada!"}, stacktest.MariaColumn(t, root, "CALL ansi()"))
}

// readAll is a database of the old server as a user that may read all of it.
func readAll(t *testing.T, database, user string) engine.Target {
	t.Helper()
	return oldTarget(t, old, database, user, "ALL ON "+stacktest.MariaIdent(database)+".*", "SELECT ON mysql.proc")
}

func TestTransfer_WhatTheLoginMayNotSee(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	for _, srv := range []stacktest.Maria{old, src} {
		t.Run(srv.Host, func(t *testing.T) {
			t.Parallel()
			srcDB, dstDB := srv.Database(t, "src"), dst.Database(t, "dst")
			oldFixture(t, srv.Open(t, "root", stacktest.MariaRoot, srcDB))
			to := siphon.ToDatabase{Target: dst.Target(dstDB)}
			on := " ON " + stacktest.MariaIdent(srcDB) + ".*"
			noViews := siphon.Objects{Views: siphon.IncludeNo}

			// Nothing but tables: everything else is missing, and said to be.
			user := "blind_" + strings.ReplaceAll(srv.Host, "-", "_")
			from := oldTarget(t, srv, srcDB, user, "SELECT"+on)
			result := transfer(t, client, siphon.TransferRequest{From: from, To: to, Selection: noViews})
			var kinds []string
			grants := []string{}
			for _, n := range result.Notices {
				if n.Code == siphon.NoticeUnseen {
					kinds = append(kinds, n.Subject)
					_, grant, found := strings.Cut(n.Text, "run: ")
					require.True(t, found, n.Text)
					grants = append(grants, grant)
				}
			}
			require.Equal(t, []string{"routines", "triggers", "events"}, kinds)
			require.Empty(t, named(t, dst, dstDB))

			// It sees the routines, and may not read them.
			stacktest.Exec(t, srv.Root(t), "GRANT EXECUTE"+on+" TO '"+user+"'@'%'")
			_, err := client.PrepareTransfer(stacktest.Context(t), siphon.TransferRequest{From: from, To: to, Selection: noViews})
			require.ErrorIs(t, err, siphon.ErrCodeHidden)
			require.ErrorContains(t, err, "add_log, twice")

			// What is said to grant is all it takes.
			stacktest.Exec(t, srv.Root(t), grants...)
			result = transfer(t, client, siphon.TransferRequest{From: from, To: to, Selection: noViews})
			require.NotContains(t, stacktest.Codes(result.Notices), siphon.NoticeUnseen)
			require.Equal(t, []string{"event nightly", "routine FUNCTION twice", "routine PROCEDURE add_log", "trigger orders_ai"}, named(t, dst, dstDB))
		})
	}
}

func TestTransfer_ViewWithoutItsOwner(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB, dstDB := old.Database(t, "src"), dst.Database(t, "dst")
	root := old.Open(t, "root", stacktest.MariaRoot, srcDB)
	oldFixture(t, root)
	stacktest.Exec(t, root, "CREATE OR REPLACE USER 'left_us'@'%'", "GRANT ALL ON *.* TO 'left_us'@'%'",
		"CREATE DEFINER = 'left_us'@'%' FUNCTION half(n INT) RETURNS INT DETERMINISTIC RETURN n / 2",
		"CREATE DEFINER = 'left_us'@'%' VIEW big AS SELECT half(id) AS n FROM orders",
		"CREATE DEFINER = 'left_us'@'%' VIEW plain AS SELECT id FROM orders", "DROP USER 'left_us'@'%'")
	req := siphon.TransferRequest{From: readAll(t, srcDB, "view_reader"), To: siphon.ToDatabase{Target: dst.Target(dstDB)}, SkipBroken: true}
	result := transfer(t, client, req)
	left := notice(t, result.Notices, siphon.NoticeBrokenViews)
	require.Equal(t, "big", left.Subject)
	require.Equal(t, []string{"event nightly", "routine FUNCTION half", "routine FUNCTION twice", "routine PROCEDURE add_log",
		"trigger orders_ai", "view doubled", "view plain"}, named(t, dst, dstDB))
	// The server can still read a view without its owner, and names its columns
	// by a database that is not there.
	require.Equal(t, []string{"1", "2"}, stacktest.MariaColumn(t, dst.Open(t, stacktest.User, stacktest.Password, dstDB), "SELECT id FROM plain ORDER BY id"))

	// Without leave to, nothing is left out.
	req.SkipBroken = false
	_, err := stacktest.Transfer(t, client, req)
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
}

// A word that was none when a routine was made is reserved on a newer server.
func TestTransfer_ReservedSince(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB, dstDB := old.Database(t, "src"), dst.Database(t, "dst")
	root := old.Open(t, "root", stacktest.MariaRoot, srcDB)
	oldFixture(t, root)
	stacktest.Exec(t, root,
		"CREATE PROCEDURE a_page()\nBEGIN\n  DECLARE offset INT;\n  SELECT 'secret', offset;\nEND",
		"CREATE FUNCTION b_page() RETURNS INT DETERMINISTIC BEGIN DECLARE offset INT DEFAULT 1; RETURN offset; END",
		"CREATE TRIGGER log_bi BEFORE INSERT ON log FOR EACH ROW BEGIN DECLARE offset INT; END",
		"CREATE VIEW paged AS SELECT b_page() AS n")
	from := readAll(t, srcDB, "word_reader")
	req := siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: dst.Target(dstDB)}, SkipBroken: true}
	result, err := stacktest.Transfer(t, client, req)
	require.ErrorIs(t, err, siphon.ErrTransferFailed)

	require.Equal(t, "trigger log_bi (line 1), function b_page (line 3), procedure a_page (line 3)", notice(t, result.Notices, mariadb.NoticeWillNotLoad).Subject)
	failed := map[engine.Phase]string{}
	for _, step := range result.Steps {
		if step.Status != engine.StatusDone {
			require.Equal(t, engine.StatusFailed, step.Status, "%s: %v", step.Phase, step.Err)
			failed[step.Phase] = step.Err.Error()
		}
	}
	require.Len(t, failed, 3)
	require.Contains(t, failed[mariadb.PhaseRoutines], "procedure a_page: ERROR 1064")
	require.Contains(t, failed[mariadb.PhaseRoutines], "function b_page: ERROR 1064")
	require.Contains(t, failed[mariadb.PhaseTriggers], "trigger log_bi: ERROR 1064")
	require.Contains(t, failed[mariadb.PhaseViews], "view paged: ERROR 1305")
	// Everything else arrives, and no view is left a stand-in.
	require.Equal(t, []string{"event nightly", "routine FUNCTION twice", "routine PROCEDURE add_log", "trigger orders_ai", "view doubled"}, named(t, dst, dstDB))
	require.EqualValues(t, 4, queryInt(t, dst.Open(t, "root", stacktest.MariaRoot, dstDB), "SELECT MAX(n) FROM doubled"))

	// It is found before the database is made, too, and a server of the same
	// release is not asked.
	job, err := client.PrepareTransfer(stacktest.Context(t), siphon.TransferRequest{From: from,
		To: siphon.ToDatabase{Target: dst.Target(dst.Reserve(t, "new")), CreateDatabase: true}})
	require.NoError(t, err)
	require.Contains(t, stacktest.Codes(job.Notices), mariadb.NoticeWillNotLoad)
	require.NoError(t, job.Close())
	job, err = client.PrepareTransfer(stacktest.Context(t), siphon.TransferRequest{From: from,
		To: siphon.ToDatabase{Target: old.Target(old.Database(t, "same"))}})
	require.NoError(t, err)
	require.NotContains(t, stacktest.Codes(job.Notices), mariadb.NoticeWillNotLoad)
	require.NoError(t, job.Close())
}

func TestTransfer_IntoAServerWithABinaryLog(t *testing.T) {
	t.Parallel()
	client := newClient(t)
	srcDB, dstDB := old.Database(t, "src"), logging.Database(t, "dst")
	root := old.Open(t, "root", stacktest.MariaRoot, srcDB)
	oldFixture(t, root)
	from := readAll(t, srcDB, "log_reader")
	req := siphon.TransferRequest{From: from, To: siphon.ToDatabase{Target: logging.Target(dstDB)}}

	_, err := client.PrepareTransfer(stacktest.Context(t), req)
	require.ErrorIs(t, err, siphon.ErrWouldRefuse)
	require.ErrorContains(t, err, "1 triggers and 1 functions")
	require.ErrorContains(t, err, "log_bin_trust_function_creators")
	dstRoot := logging.Open(t, "root", stacktest.MariaRoot, dstDB)
	require.Zero(t, queryInt(t, dstRoot, "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE()"))

	// Who carries on is told, and gets the rest.
	req.ContinueOnError = true
	result, err := stacktest.Transfer(t, client, req)
	require.ErrorIs(t, err, siphon.ErrTransferFailed)
	require.Contains(t, stacktest.Codes(result.Notices), mariadb.NoticeBinaryLog)
	require.Equal(t, []string{"event nightly", "routine PROCEDURE add_log"}, named(t, logging, dstDB))
	req.ContinueOnError = false

	// SUPER is enough for what says what it does.
	req.To = siphon.ToDatabase{Target: oldTarget(t, logging, dstDB, "log_super", "SUPER ON *.*", "ALL ON "+stacktest.MariaIdent(dstDB)+".*")}
	transfer(t, client, req)
	require.Len(t, named(t, logging, dstDB), 5)
	stacktest.Exec(t, root, "CREATE FUNCTION unsaid() RETURNS INT RETURN 1")
	_, err = client.PrepareTransfer(stacktest.Context(t), req)
	require.ErrorIs(t, err, siphon.ErrWouldRefuse)
	require.ErrorContains(t, err, "unsaid")
	require.NotContains(t, err.Error(), "twice")

	// A restore is refused the same way, by what the backup holds.
	backup, err := client.PrepareBackup(stacktest.Context(t), siphon.BackupRequest{From: from, Dir: filepath.Join(t.TempDir(), "backup")})
	require.NoError(t, err)
	done, err := backup.Run(stacktest.Context(t), nil)
	require.NoError(t, err)
	require.NoError(t, backup.Close())
	restore := siphon.RestoreRequest{Dir: done.Dir, To: logging.Target(logging.Database(t, "restored"))}
	_, err = client.PrepareRestore(stacktest.Context(t), restore)
	require.ErrorIs(t, err, siphon.ErrWouldRefuse)
	restore.Selection = siphon.Objects{Triggers: siphon.IncludeNo}
	job, err := client.PrepareRestore(stacktest.Context(t), restore)
	require.NoError(t, err)
	require.Contains(t, stacktest.Codes(job.Notices), mariadb.NoticeBinaryLog)
	require.NoError(t, job.Close())
}

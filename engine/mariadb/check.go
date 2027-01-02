package mariadb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/jlrickert/siphon/engine"
)

// The codes of the obstacles CheckLoad finds.
const (
	// NoticeBinaryLog: the server writes a binary log, and takes no triggers
	// or functions from this user because of it.
	NoticeBinaryLog = "binary-log"
	// NoticeWillNotLoad: routines, triggers or events the server cannot read,
	// most often as a name in them is a reserved word there.
	NoticeWillNotLoad = "will-not-load"
)

// showCode is the privilege to read the code of others' routines, which
// MariaDB has from 11.3.
const showCode = "SHOW CREATE ROUTINE"

// login is who a session is and where, for the grants it would need.
type login struct{ account, database, version string }

func (s *session) login(ctx context.Context, conn *sql.Conn) (login, error) {
	var l login
	err := conn.QueryRowContext(ctx, "SELECT CURRENT_USER(), COALESCE(DATABASE(), ''), VERSION()").Scan(&l.account, &l.database, &l.version)
	if err != nil {
		return l, fmt.Errorf("mariadb: reading who the user is: %w", err)
	}
	return l, nil
}

// unseen says what of the database the user may not see all of. The server
// leaves out what the user has no privilege on, and says nothing of it.
func (s *session) unseen(ctx context.Context, conn *sql.Conn, tables []engine.Table) ([]engine.Unseen, error) {
	who, err := s.login(ctx, conn)
	if err != nil {
		return nil, err
	}
	all, err := readGrants(ctx, conn)
	if err != nil {
		return nil, err
	}
	everywhere := " ON " + quoteIdent(who.database) + ".*"
	var found []engine.Unseen
	if !all.may(who.database, "EXECUTE", "ALTER ROUTINE", "CREATE ROUTINE", showCode) && !all.mayOn("mysql", "proc", "SELECT") {
		found = append(found, engine.Unseen{Kind: engine.CoverRoutines, Grant: who.codeGrant()})
	}
	if slices.ContainsFunc(tables, func(t engine.Table) bool { return !all.mayOn(who.database, t.Name, "TRIGGER") }) {
		found = append(found, engine.Unseen{Kind: engine.CoverTriggers, Grant: who.grant("TRIGGER" + everywhere)})
	}
	if !all.may(who.database, "EVENT") {
		found = append(found, engine.Unseen{Kind: engine.CoverEvents, Grant: who.grant("EVENT" + everywhere)})
	}
	return found, nil
}

// codeGrant is the statement that lets the user see every routine of the
// database and read its code.
func (l login) codeGrant() string {
	isMaria := strings.Contains(l.version, "MariaDB")
	switch release := series(l.version); {
	case isMaria && slices.Compare(release, []int{11, 3}) >= 0:
		return l.grant(showCode + " ON " + quoteIdent(l.database) + ".*")
	case !isMaria && slices.Compare(release, []int{8, 0}) >= 0:
		return l.grant("SHOW_ROUTINE ON *.*")
	}
	// The table the server keeps them in.
	return l.grant("SELECT ON `mysql`.`proc`")
}

// grant is the statement that grants what to the user.
func (l login) grant(what string) string {
	// A user's name may have an @ in it, and a host's may not.
	user, host := l.account, "%"
	if at := strings.LastIndex(l.account, "@"); at >= 0 {
		user, host = l.account[:at], l.account[at+1:]
	}
	return "GRANT " + what + " TO " + quoteString(user) + "@" + quoteString(host)
}

// readableCode refuses routines whose code the user may not read: the dump
// tool stops at the first, when everything before it has moved.
func (s *session) readableCode(ctx context.Context, conn *sql.Conn) error {
	var hidden []string
	err := each(ctx, conn, "looking for routines whose code is hidden", `
		SELECT ROUTINE_NAME FROM information_schema.ROUTINES
		WHERE ROUTINE_SCHEMA = DATABASE() AND ROUTINE_DEFINITION IS NULL ORDER BY ROUTINE_NAME`, func(rows *sql.Rows) error {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		hidden = append(hidden, name)
		return nil
	})
	if err != nil || len(hidden) == 0 {
		return err
	}
	who, err := s.login(ctx, conn)
	if err != nil {
		return err
	}
	return fmt.Errorf("mariadb: %w: %s. Another user made them; on that server, run: %s", engine.ErrCodeHidden, strings.Join(hidden, ", "), who.codeGrant())
}

// CheckLoad implements engine.LoadChecker: it looks at what the binary log
// makes the server refuse, and has it read the code of what moves.
func (s *session) CheckLoad(ctx context.Context, from engine.Session, spec engine.Spec) ([]engine.Obstacle, error) {
	var source *session
	if from != nil {
		var ok bool
		if source, ok = from.(*session); !ok {
			return nil, fmt.Errorf("mariadb: a move from a %T", from)
		}
	}
	if len(spec.Triggers)+len(spec.Routines)+len(spec.Events) == 0 {
		return nil, nil
	}
	found, err := s.checkBinaryLog(ctx, source, spec)
	if err != nil || source == nil {
		return found, err
	}
	unread, err := s.checkCode(ctx, source, spec)
	return append(found, unread...), err
}

// checkBinaryLog looks for triggers and functions the server would refuse
// because of its binary log: all of a user without SUPER, and of one with it
// the functions that do not declare what they do.
func (s *session) checkBinaryLog(ctx context.Context, source *session, spec engine.Spec) ([]engine.Obstacle, error) {
	var logs, trusts bool
	if err := s.db.QueryRowContext(ctx, "SELECT @@log_bin, @@log_bin_trust_function_creators").Scan(&logs, &trusts); err != nil {
		return nil, fmt.Errorf("mariadb: reading the settings of the binary log: %w", err)
	}
	if !logs || trusts {
		return nil, nil
	}
	all, err := readGrants(ctx, s.db)
	if err != nil {
		return nil, err
	}
	super := slices.ContainsFunc(all, func(g grant) bool { return g.database == "*" && g.object == "*" && g.has("SUPER") })

	const setting = "set log_bin_trust_function_creators to 1 there"
	obstacle := func(blocks bool, text string) []engine.Obstacle {
		return []engine.Obstacle{{Notice: engine.Notice{Code: NoticeBinaryLog, Text: text}, Blocks: blocks}}
	}
	if source == nil {
		switch {
		case super:
			return nil, nil
		case len(spec.Triggers) > 0:
			return obstacle(true, "the destination writes a binary log and takes no triggers or functions from this login because of it: "+setting+", or use a login with SUPER"), nil
		}
		return obstacle(false, "the destination writes a binary log and takes no functions from this login because of it, if there are any: "+setting+", or use a login with SUPER"), nil
	}

	var functions, undeclared []string
	if len(spec.Routines) > 0 {
		err := each(ctx, source.db, "listing functions", `
			SELECT ROUTINE_NAME, IS_DETERMINISTIC = 'YES' OR SQL_DATA_ACCESS IN ('NO SQL', 'READS SQL DATA')
			FROM information_schema.ROUTINES
			WHERE ROUTINE_SCHEMA = DATABASE() AND ROUTINE_TYPE = 'FUNCTION' ORDER BY ROUTINE_NAME`, func(rows *sql.Rows) error {
			var name string
			var declared bool
			if err := rows.Scan(&name, &declared); err != nil {
				return err
			}
			functions = append(functions, name)
			if !declared {
				undeclared = append(undeclared, name)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	switch {
	case !super && len(functions)+len(spec.Triggers) > 0:
		return obstacle(true, fmt.Sprintf("the destination writes a binary log and takes no triggers or functions from this login because of it (%d triggers and %d functions are to move): %s, or use a login with SUPER",
			len(spec.Triggers), len(functions), setting)), nil
	case super && len(undeclared) > 0:
		return obstacle(true, "the destination writes a binary log and takes no function that is not declared DETERMINISTIC, NO SQL or READS SQL DATA because of it ("+
			strings.Join(undeclared, ", ")+"): "+setting), nil
	}
	return nil, nil
}

// The server's codes for what it cannot read in a statement: its syntax, a
// system variable, a value of one, a character set and a collation.
var cannotRead = []uint16{1064, unknownVariable, 1231, errUnknownCharset, errUnknownCollation}

// unprepared is the server's code for a statement it cannot prepare. Releases
// before 10.6 can prepare no CREATE PROCEDURE.
const unprepared = 1295

var errorLine = regexp.MustCompile(` at line (\d+)$`)

// checkCode has the server read the code of every trigger, routine and event
// that moves, which making a prepared statement of it does and nothing more:
// that takes no privilege, and creates nothing. What a release cannot read is
// most often a name that is a reserved word there and was not where it came
// from. A server of the source's own release is not asked.
func (s *session) checkCode(ctx context.Context, source *session, spec engine.Spec) ([]engine.Obstacle, error) {
	here, err := s.Version(ctx)
	if err != nil {
		return nil, err
	}
	there, err := source.Version(ctx)
	if err != nil {
		return nil, err
	}
	if slices.Equal(series(here), series(there)) {
		return nil, nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}
	// Its sql_mode is changed, so it is not used again.
	defer func() {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	}()
	// A statement is read only with a database in use; which does not matter,
	// and the one that is moved into may be still to be made.
	if _, err := conn.ExecContext(ctx, "USE information_schema"); err != nil {
		return nil, fmt.Errorf("mariadb: %w", err)
	}

	var refused []string
	for _, object := range codeOf(spec) {
		var serverErr *mysql.MySQLError
		mode, create, err := source.showCreate(ctx, object)
		if errors.As(err, &serverErr) {
			// Not one of these after all, such as a package.
			continue
		} else if err != nil {
			return nil, err
		}
		err = prepare(ctx, conn, mode, create)
		switch {
		case err == nil:
		case !errors.As(err, &serverErr):
			return nil, fmt.Errorf("mariadb: having the code of %s read: %w", object.name, err)
		case serverErr.Number == unprepared:
			return nil, nil
		case slices.Contains(cannotRead, serverErr.Number):
			name := strings.ToLower(object.kind) + " " + object.name
			if line := errorLine.FindStringSubmatch(serverErr.Message); line != nil {
				name += " (line " + line[1] + ")"
			}
			refused = append(refused, name)
		}
	}
	if len(refused) == 0 {
		return nil, nil
	}
	list := strings.Join(refused, ", ")
	return []engine.Obstacle{{Notice: engine.Notice{Code: NoticeWillNotLoad, Subject: list,
		Text: fmt.Sprintf("the destination (%s) cannot read these, so they will not arrive: %s. Most often a name in them has become a reserved word, such as offset: rename it, or put it in backticks", here, list)}}}, nil
}

// prepare has the server read a statement as it does in mode.
func prepare(ctx context.Context, conn *sql.Conn, mode, statement string) error {
	if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode = "+quoteString(mode)); err != nil {
		return err
	}
	prepared, err := conn.PrepareContext(ctx, statement)
	if err != nil {
		return err
	}
	return prepared.Close()
}

// coded is something made of code, by the words SHOW CREATE wants for it.
type coded struct{ kind, name string }

// codeOf are the triggers, routines and events of spec.
func codeOf(spec engine.Spec) []coded {
	var all []coded
	for _, trigger := range spec.Triggers {
		all = append(all, coded{"TRIGGER", trigger.Name})
	}
	for _, routine := range spec.Routines {
		kind := "FUNCTION"
		if routine.Type == engine.Procedure {
			kind = "PROCEDURE"
		}
		all = append(all, coded{kind, routine.Name})
	}
	for _, event := range spec.Events {
		all = append(all, coded{"EVENT", event.Name})
	}
	return all
}

// showCreate returns the statement that made object, and the sql_mode it is
// read in.
func (s *session) showCreate(ctx context.Context, object coded) (mode, create string, err error) {
	err = each(ctx, s.db, "reading the code of "+object.name, "SHOW CREATE "+object.kind+" "+quoteIdent(object.name), func(rows *sql.Rows) error {
		columns, err := rows.Columns()
		if err != nil {
			return err
		}
		values := make([]sql.NullString, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return err
		}
		for i, column := range columns {
			switch {
			case column == "sql_mode":
				mode = values[i].String
			case strings.HasPrefix(column, "Create "), column == "SQL Original Statement":
				create = values[i].String
			}
		}
		return nil
	})
	return mode, create, err
}

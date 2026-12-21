package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/jlrickert/siphon/engine"
)

// statements is what database/sql's DB and Conn have in common.
type statements interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// runStatement runs one statement and collects what it returns, every
// value as text.
func runStatement(ctx context.Context, db statements, statement string, opts engine.QueryOptions) (*engine.QueryResult, error) {
	if opts.Write {
		done, err := db.ExecContext(ctx, statement)
		if err != nil {
			return nil, err
		}
		result := &engine.QueryResult{}
		if affected, err := done.RowsAffected(); err == nil {
			result.Affected = affected
		}
		return result, nil
	}

	rows, err := db.QueryContext(ctx, statement)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	result := &engine.QueryResult{Columns: columns, Rows: [][]string{}}
	values := make([]any, len(columns))
	targets := make([]any, len(columns))
	for i := range values {
		targets[i] = &values[i]
	}
	for rows.Next() {
		if opts.MaxRows > 0 && len(result.Rows) == opts.MaxRows {
			result.Truncated = true
			break
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		row := make([]string, len(values))
		for i, value := range values {
			row[i] = text(value)
		}
		result.Rows = append(result.Rows, row)
	}
	return result, rows.Err()
}

// text renders a value the driver returned. The driver turns the text of
// a column declared DATE, DATETIME or TIMESTAMP into a time; it is written
// back as SQLite's own date functions write one, in UTC without a zone.
func text(value any) string {
	switch v := value.(type) {
	case nil:
		return engine.NullText
	case []byte:
		return string(v)
	case string:
		return v
	case time.Time:
		if v.Location() == time.UTC {
			return v.Format("2006-01-02 15:04:05.999999999")
		}
		return v.Format("2006-01-02 15:04:05.999999999-07:00")
	}
	return fmt.Sprint(value)
}

// The tokens and states of sqlite3_complete (SQLite's complete.c), which
// tells where a statement ends: at a semicolon, except inside the body of
// CREATE TRIGGER, which ends at END followed by a semicolon.
const (
	tokSemi = iota
	tokSpace
	tokOther
	tokExplain
	tokCreate
	tokTemp
	tokTrigger
	tokEnd
)

const (
	stateInvalid = iota
	stateStart
	stateNormal
	stateExplain
	stateCreate
	stateTrigger
	stateSemi
	stateEnd
)

var completeTrans = [8][8]int{
	//                SEMI         SPACE         OTHER         EXPLAIN       CREATE        TEMP          TRIGGER       END
	stateInvalid: {stateStart, stateInvalid, stateNormal, stateExplain, stateCreate, stateNormal, stateNormal, stateNormal},
	stateStart:   {stateStart, stateStart, stateNormal, stateExplain, stateCreate, stateNormal, stateNormal, stateNormal},
	stateNormal:  {stateStart, stateNormal, stateNormal, stateNormal, stateNormal, stateNormal, stateNormal, stateNormal},
	stateExplain: {stateStart, stateExplain, stateExplain, stateNormal, stateCreate, stateNormal, stateNormal, stateNormal},
	stateCreate:  {stateStart, stateCreate, stateNormal, stateNormal, stateNormal, stateCreate, stateTrigger, stateNormal},
	stateTrigger: {stateSemi, stateTrigger, stateTrigger, stateTrigger, stateTrigger, stateTrigger, stateTrigger, stateTrigger},
	stateSemi:    {stateSemi, stateSemi, stateTrigger, stateTrigger, stateTrigger, stateTrigger, stateTrigger, stateEnd},
	stateEnd:     {stateStart, stateEnd, stateTrigger, stateTrigger, stateTrigger, stateTrigger, stateTrigger, stateTrigger},
}

// countStatements returns how many statements sql holds, by SQLite's own
// rule for where one ends. Comments and empty statements (a lone ';') do
// not count; text after the last semicolon does.
func countStatements(sql string) int {
	state, count := stateStart, 0
	for i := 0; i < len(sql); {
		token, next := nextToken(sql, i)
		was := state
		state = completeTrans[state][token]
		if token == tokSemi && state == stateStart && was != stateStart && was != stateInvalid {
			count++
		}
		i = next
	}
	if state != stateStart && state != stateInvalid {
		count++
	}
	return count
}

// nextToken returns the kind of the token at sql[i:] and where the next
// one starts.
func nextToken(sql string, i int) (int, int) {
	c := sql[i]
	switch {
	case c == ';':
		return tokSemi, i + 1
	case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f':
		return tokSpace, i + 1
	case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
		end := strings.Index(sql[i+2:], "*/")
		if end < 0 {
			// An unterminated comment runs to the end; SQLite takes the
			// statement as incomplete, so it is still one.
			return tokOther, len(sql)
		}
		return tokSpace, i + 2 + end + 2
	case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
		end := strings.IndexByte(sql[i:], '\n')
		if end < 0 {
			return tokSpace, len(sql)
		}
		return tokSpace, i + end + 1
	case c == '[':
		end := strings.IndexByte(sql[i+1:], ']')
		if end < 0 {
			return tokOther, len(sql)
		}
		return tokOther, i + 1 + end + 1
	case c == '"' || c == '\'' || c == '`':
		// A quote ends at the next one; a doubled quote is the next token,
		// which is just as well OTHER.
		end := strings.IndexByte(sql[i+1:], c)
		if end < 0 {
			return tokOther, len(sql)
		}
		return tokOther, i + 1 + end + 1
	case isIdentChar(c):
		j := i
		for j < len(sql) && isIdentChar(sql[j]) {
			j++
		}
		switch strings.ToLower(sql[i:j]) {
		case "create":
			return tokCreate, j
		case "trigger":
			return tokTrigger, j
		case "temp", "temporary":
			return tokTemp, j
		case "end":
			return tokEnd, j
		case "explain":
			return tokExplain, j
		}
		return tokOther, j
	}
	return tokOther, i + 1
}

// isIdentChar reports whether c can be part of an identifier or keyword,
// as SQLite's IdChar: letters, digits, '_', '$', and every byte of a
// character beyond ASCII.
func isIdentChar(c byte) bool {
	return c >= 0x80 || c == '_' || c == '$' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

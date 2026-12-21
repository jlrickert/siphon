package fakeengine

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/jlrickert/siphon/engine"
)

// The fake engine reads a little SQL: enough for row filters as
// engine.RowFilter.Render writes them, and for the statements tests run
// through siphon's Query:
//
//	SELECT * | COUNT(*) | MAX(c) | MIN(c) | c, … FROM t [WHERE …] [ORDER BY c|n]
//	SELECT n
//	DELETE FROM t [WHERE …]
//	UPDATE t SET c = v [WHERE …]
//	INSERT INTO t VALUES (v, …)
//	CALL purge(t)          deletes every row of t
//
// Conditions are comparisons (=, !=, <>, <, <=, >, >=) of a column with a
// number or a 'string', joined with AND and OR, in parentheses as needed.

type token struct {
	kind  byte // i identifier, n number, s string, o operator or punctuation
	value string
}

func tokenize(s string) ([]token, error) {
	var tokens []token
	for i := 0; i < len(s); {
		c := rune(s[i])
		switch {
		case unicode.IsSpace(c):
			i++
		case c == '"' || c == '`':
			end := strings.IndexRune(s[i+1:], c)
			if end < 0 {
				return nil, fmt.Errorf("unterminated identifier")
			}
			tokens = append(tokens, token{'i', s[i+1 : i+1+end]})
			i += end + 2
		case c == '\'':
			var b strings.Builder
			j := i + 1
			for ; j < len(s); j++ {
				if s[j] == '\'' {
					if j+1 < len(s) && s[j+1] == '\'' {
						b.WriteByte('\'')
						j++
						continue
					}
					break
				}
				b.WriteByte(s[j])
			}
			if j >= len(s) {
				return nil, fmt.Errorf("unterminated string")
			}
			tokens = append(tokens, token{'s', b.String()})
			i = j + 1
		case unicode.IsDigit(c) || (c == '-' && i+1 < len(s) && unicode.IsDigit(rune(s[i+1]))):
			j := i + 1
			for j < len(s) && (unicode.IsDigit(rune(s[j])) || s[j] == '.') {
				j++
			}
			tokens = append(tokens, token{'n', s[i:j]})
			i = j
		case unicode.IsLetter(c) || c == '_':
			j := i + 1
			for j < len(s) && (unicode.IsLetter(rune(s[j])) || unicode.IsDigit(rune(s[j])) || s[j] == '_' || s[j] == '.') {
				j++
			}
			tokens = append(tokens, token{'i', s[i:j]})
			i = j
		case strings.HasPrefix(s[i:], "<=") || strings.HasPrefix(s[i:], ">=") || strings.HasPrefix(s[i:], "!=") || strings.HasPrefix(s[i:], "<>"):
			tokens = append(tokens, token{'o', s[i : i+2]})
			i += 2
		case strings.ContainsRune("=<>(),*;", c):
			tokens = append(tokens, token{'o', string(c)})
			i++
		default:
			return nil, fmt.Errorf("unexpected %q", c)
		}
	}
	return tokens, nil
}

// expr is a condition on a row.
type expr struct {
	op          string // and, or, or a comparison
	left, right *expr
	column      string
	value       string
}

func (e *expr) eval(t *Table, row []string) (bool, error) {
	switch e.op {
	case "and", "or":
		l, err := e.left.eval(t, row)
		if err != nil {
			return false, err
		}
		if e.op == "and" && !l {
			return false, nil
		}
		if e.op == "or" && l {
			return true, nil
		}
		return e.right.eval(t, row)
	}
	i := t.column(e.column)
	if i < 0 {
		return false, fmt.Errorf("no column %s in %s", e.column, t.Def.Name)
	}
	c := compareValues(row[i], e.value)
	switch e.op {
	case "=":
		return c == 0, nil
	case "!=", "<>":
		return c != 0, nil
	case "<":
		return c < 0, nil
	case "<=":
		return c <= 0, nil
	case ">":
		return c > 0, nil
	case ">=":
		return c >= 0, nil
	}
	return false, fmt.Errorf("unknown operator %s", e.op)
}

type parser struct {
	tokens []token
	pos    int
}

func (p *parser) peek() token {
	if p.pos < len(p.tokens) {
		return p.tokens[p.pos]
	}
	return token{}
}

func (p *parser) next() token {
	t := p.peek()
	p.pos++
	return t
}

func (p *parser) keyword(word string) bool {
	if t := p.peek(); t.kind == 'i' && strings.EqualFold(t.value, word) {
		p.pos++
		return true
	}
	return false
}

func (p *parser) punct(value string) bool {
	if t := p.peek(); t.kind == 'o' && t.value == value {
		p.pos++
		return true
	}
	return false
}

func (p *parser) done() bool { return p.pos >= len(p.tokens) }

func (p *parser) or() (*expr, error) {
	left, err := p.and()
	if err != nil {
		return nil, err
	}
	for p.keyword("OR") {
		right, err := p.and()
		if err != nil {
			return nil, err
		}
		left = &expr{op: "or", left: left, right: right}
	}
	return left, nil
}

func (p *parser) and() (*expr, error) {
	left, err := p.factor()
	if err != nil {
		return nil, err
	}
	for p.keyword("AND") {
		right, err := p.factor()
		if err != nil {
			return nil, err
		}
		left = &expr{op: "and", left: left, right: right}
	}
	return left, nil
}

func (p *parser) factor() (*expr, error) {
	if p.punct("(") {
		e, err := p.or()
		if err != nil {
			return nil, err
		}
		if !p.punct(")") {
			return nil, fmt.Errorf("missing )")
		}
		return e, nil
	}
	column := p.next()
	if column.kind != 'i' {
		return nil, fmt.Errorf("expected a column, found %q", column.value)
	}
	op := p.next()
	if op.kind != 'o' || !strings.Contains("= != <> < <= > >=", op.value) || op.value == "(" {
		return nil, fmt.Errorf("expected a comparison after %s", column.value)
	}
	value := p.next()
	if value.kind != 'n' && value.kind != 's' {
		return nil, fmt.Errorf("expected a value after %s %s", column.value, op.value)
	}
	return &expr{op: op.value, column: column.value, value: value.value}, nil
}

func parseCondition(s string) (*expr, error) {
	tokens, err := tokenize(s)
	if err != nil {
		return nil, err
	}
	p := &parser{tokens: tokens}
	e, err := p.or()
	if err != nil {
		return nil, err
	}
	if !p.done() {
		return nil, fmt.Errorf("unexpected %q", p.peek().value)
	}
	return e, nil
}

// query is a statement of the fake's SQL, read.
type query struct {
	verb    string // select, delete, update, insert, call, value
	table   string
	columns []string // select: *, count, max:c, min:c, or column names
	where   *expr
	orderBy string
	set     [2]string
	values  []string
}

// writes reports whether the statement changes the database.
func (q *query) writes() bool { return q.verb != "select" && q.verb != "value" }

func parseQuery(statement string) (*query, error) {
	tokens, err := tokenize(statement)
	if err != nil {
		return nil, err
	}
	for len(tokens) > 0 && tokens[len(tokens)-1] == (token{'o', ";"}) {
		tokens = tokens[:len(tokens)-1]
	}
	for _, t := range tokens {
		if t == (token{'o', ";"}) {
			return nil, fmt.Errorf("one statement at a time: this holds several")
		}
	}
	p := &parser{tokens: tokens}
	q := &query{}
	switch {
	case p.keyword("SELECT"):
		q.verb = "select"
		if t := p.peek(); t.kind == 'n' && len(tokens) == 2 {
			return &query{verb: "value", values: []string{t.value}}, nil
		}
		for {
			switch {
			case p.punct("*"):
				q.columns = append(q.columns, "*")
			case p.keyword("COUNT"):
				if !p.punct("(") || !p.punct("*") || !p.punct(")") {
					return nil, fmt.Errorf("COUNT takes (*)")
				}
				q.columns = append(q.columns, "count")
			case p.peek().kind == 'i' && (strings.EqualFold(p.peek().value, "MAX") || strings.EqualFold(p.peek().value, "MIN")):
				fn := strings.ToLower(p.next().value)
				column := ""
				if p.punct("(") {
					column = p.next().value
				}
				if column == "" || !p.punct(")") {
					return nil, fmt.Errorf("%s takes a column", fn)
				}
				q.columns = append(q.columns, fn+":"+column)
			case p.peek().kind == 'i' && !strings.EqualFold(p.peek().value, "FROM"):
				q.columns = append(q.columns, p.next().value)
			default:
				return nil, fmt.Errorf("expected what to select")
			}
			if !p.punct(",") {
				break
			}
		}
		if !p.keyword("FROM") {
			return nil, fmt.Errorf("expected FROM")
		}
		q.table = p.next().value
	case p.keyword("DELETE"):
		q.verb = "delete"
		if !p.keyword("FROM") {
			return nil, fmt.Errorf("expected FROM")
		}
		q.table = p.next().value
	case p.keyword("UPDATE"):
		q.verb = "update"
		q.table = p.next().value
		if !p.keyword("SET") {
			return nil, fmt.Errorf("expected SET")
		}
		column := p.next()
		if !p.punct("=") {
			return nil, fmt.Errorf("expected =")
		}
		value := p.next()
		q.set = [2]string{column.value, value.value}
	case p.keyword("INSERT"):
		q.verb = "insert"
		if !p.keyword("INTO") {
			return nil, fmt.Errorf("expected INTO")
		}
		q.table = p.next().value
		if !p.keyword("VALUES") || !p.punct("(") {
			return nil, fmt.Errorf("expected VALUES (")
		}
		for {
			v := p.next()
			if v.kind != 'n' && v.kind != 's' {
				return nil, fmt.Errorf("expected a value")
			}
			q.values = append(q.values, v.value)
			if !p.punct(",") {
				break
			}
		}
		if !p.punct(")") {
			return nil, fmt.Errorf("expected )")
		}
		return q, p.finish()
	case p.keyword("CALL"):
		q.verb = "call"
		if !p.keyword("purge") || !p.punct("(") {
			return nil, fmt.Errorf("the only procedure is purge(table)")
		}
		q.table = p.next().value
		if !p.punct(")") {
			return nil, fmt.Errorf("expected )")
		}
		return q, p.finish()
	default:
		return nil, fmt.Errorf("syntax error: %q", statement)
	}
	if q.table == "" {
		return nil, fmt.Errorf("expected a table")
	}
	if p.keyword("WHERE") {
		if q.where, err = p.or(); err != nil {
			return nil, err
		}
	}
	if q.verb == "select" && p.keyword("ORDER") {
		if !p.keyword("BY") {
			return nil, fmt.Errorf("expected BY")
		}
		q.orderBy = p.next().value
	}
	return q, p.finish()
}

func (p *parser) finish() error {
	if !p.done() {
		return fmt.Errorf("unexpected %q", p.peek().value)
	}
	return nil
}

// readOnlyMessage is what the fake server says to a statement that writes in a
// read-only transaction.
const readOnlyMessage = "cannot execute this statement in a read-only transaction"

// run carries out a query on db. It changes db only for a statement that
// writes, and refuses one when readOnly: that is the server's doing, not a
// reading of the statement by the caller.
func (db *DB) run(statement string, opts engine.QueryOptions) (*engine.QueryResult, bool, error) {
	q, err := parseQuery(statement)
	if err != nil {
		return nil, false, err
	}
	if q.writes() && opts.ReadOnly {
		return nil, false, fmt.Errorf("%s", readOnlyMessage)
	}
	if q.verb == "value" {
		return &engine.QueryResult{Columns: []string{q.values[0]}, Rows: [][]string{{q.values[0]}}}, false, nil
	}
	t, ok := db.Tables[q.table]
	if !ok {
		return nil, false, fmt.Errorf("no such table %s", q.table)
	}
	match := func(row []string) (bool, error) {
		if q.where == nil {
			return true, nil
		}
		return q.where.eval(t, row)
	}
	var kept [][]string
	var matched int64
	for _, row := range t.Rows {
		ok, err := match(row)
		if err != nil {
			return nil, false, err
		}
		if ok {
			matched++
		}
		if ok != (q.verb == "delete" || q.verb == "call") {
			kept = append(kept, row)
		}
	}
	switch q.verb {
	case "delete", "call":
		if q.verb == "call" {
			kept, matched = [][]string{}, int64(len(t.Rows))
		}
		t.Rows = kept
		if t.Rows == nil {
			t.Rows = [][]string{}
		}
		return &engine.QueryResult{Affected: matched}, true, nil
	case "update":
		c := t.column(q.set[0])
		if c < 0 {
			return nil, false, fmt.Errorf("no column %s in %s", q.set[0], q.table)
		}
		for _, row := range t.Rows {
			if ok, _ := match(row); ok {
				row[c] = q.set[1]
			}
		}
		return &engine.QueryResult{Affected: matched}, true, nil
	case "insert":
		next, err := db.Apply([]Statement{{Op: OpInsert, Name: q.table, Values: q.values}})
		if err != nil {
			return nil, false, err
		}
		*db = *next
		return &engine.QueryResult{Affected: 1}, true, nil
	}

	// A select.
	result := &engine.QueryResult{Rows: [][]string{}}
	if len(q.columns) == 1 && (q.columns[0] == "count" || strings.Contains(q.columns[0], ":")) {
		var value string
		switch q.columns[0] {
		case "count":
			value = strconv.FormatInt(matched, 10)
			result.Columns = []string{"COUNT(*)"}
		default:
			fn, column, _ := strings.Cut(q.columns[0], ":")
			c := t.column(column)
			if c < 0 {
				return nil, false, fmt.Errorf("no column %s in %s", column, q.table)
			}
			value = engine.NullText
			for _, row := range kept {
				if value == engine.NullText || (fn == "max") == (compareValues(row[c], value) > 0) {
					value = row[c]
				}
			}
			result.Columns = []string{strings.ToUpper(fn) + "(" + column + ")"}
		}
		result.Rows = [][]string{{value}}
		return result, false, nil
	}
	var indexes []int
	for _, column := range q.columns {
		if column == "*" {
			for i, c := range t.Def.Columns {
				indexes = append(indexes, i)
				result.Columns = append(result.Columns, c.Name)
			}
			continue
		}
		i := t.column(column)
		if i < 0 {
			return nil, false, fmt.Errorf("no column %s in %s", column, q.table)
		}
		indexes = append(indexes, i)
		result.Columns = append(result.Columns, column)
	}
	rows := kept
	if q.orderBy != "" {
		column := q.orderBy
		if n, err := strconv.Atoi(column); err == nil && n >= 1 && n <= len(result.Columns) {
			column = result.Columns[n-1]
		}
		rows = append([][]string(nil), kept...)
		if err := t.sortBy(rows, []string{column}, false); err != nil {
			return nil, false, err
		}
	}
	for _, row := range rows {
		if opts.MaxRows > 0 && len(result.Rows) == opts.MaxRows {
			result.Truncated = true
			break
		}
		out := make([]string, len(indexes))
		for i, c := range indexes {
			out[i] = row[c]
		}
		result.Rows = append(result.Rows, out)
	}
	return result, false, nil
}

package postgres

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/jlrickert/siphon/engine"
)

// OutsideKey is a foreign key of a table a move takes to one that it does
// not.
type OutsideKey struct {
	// Name is the constraint's, and Table the table it is on.
	Name  string
	Table engine.Object
	// To is the table it points at.
	To engine.Object
}

// outsideMark parts the name of a rewrite from the foreign keys it guards,
// which are in the rewrite's name because the planner that is asked for the
// rewrite has no other way to know them.
const outsideMark = " guarding "

// guarding is the rewrite id with the foreign keys to tables outside of the
// move guarded.
func guarding(id engine.RewriteID, keys []OutsideKey) (engine.RewriteID, error) {
	if len(keys) == 0 {
		return id, nil
	}
	list, err := json.Marshal(keys)
	if err != nil {
		return "", fmt.Errorf("postgresql: naming foreign keys: %w", err)
	}
	return id + outsideMark + engine.RewriteID(list), nil
}

// guarded is rewrite with the keys in list guarded in what it writes.
func guarded(rewrite engine.Rewrite, list string) (engine.Rewrite, error) {
	var keys []OutsideKey
	if err := json.Unmarshal([]byte(list), &keys); err != nil {
		return nil, fmt.Errorf("postgresql: reading the names of foreign keys: %w", err)
	}
	return func(r io.Reader, w io.Writer) error {
		guard := &keyGuard{w: w, keys: keys}
		if err := rewrite(r, guard); err != nil {
			return err
		}
		return guard.flush()
	}, nil
}

// keyGuard writes a dump on to w, with the statements that add its foreign
// keys to tables outside of the move changed so that they cannot fail the
// step for what the move left out. The step is one transaction, and the
// tables' primary keys and indexes are in it too.
//
// Whether the destination has such a table is known only there, so the
// decision is made there: the key is left out where the table is missing,
// or cannot be pointed at, and added NOT VALID where its rows are not those
// the key was made for.
type keyGuard struct {
	w    io.Writer
	keys []OutsideKey

	// line is the start of a line whose end has not been written yet.
	line []byte
	// alter is a line that starts an ALTER TABLE, held until the next says
	// what it does, and table the table it names.
	alter string
	table engine.Object
	// comment is a comment on a guarded key, held until its end.
	comment string
	// rows is set between a COPY and the end of its rows.
	rows bool
}

func (g *keyGuard) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			g.line = append(g.line, p...)
			break
		}
		g.line = append(g.line, p[:end+1]...)
		p = p[end+1:]
		if err := g.next(); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// flush writes what is held once the dump has ended.
func (g *keyGuard) flush() error {
	if len(g.line) > 0 {
		if err := g.next(); err != nil {
			return err
		}
	}
	held := g.alter + g.comment
	g.alter, g.comment = "", ""
	return g.write(held)
}

func (g *keyGuard) write(text string) error {
	if text == "" {
		return nil
	}
	_, err := io.WriteString(g.w, text)
	return err
}

// next handles the line that has been read.
func (g *keyGuard) next() error {
	raw := g.line
	g.line = g.line[:0]
	if g.rows {
		g.rows = string(bytes.TrimRight(raw, "\r\n")) != `\.`
		_, err := g.w.Write(raw)
		return err
	}
	line := string(raw)
	text := strings.TrimRight(line, "\r\n")

	if g.comment != "" {
		g.comment += line
		return g.endComment()
	}
	if g.alter != "" {
		alter := g.alter
		g.alter = ""
		if name, ok := addsForeignKey(text); ok && g.guards(g.table, name) {
			return g.write(guardKey(alter + text))
		}
		if err := g.write(alter); err != nil {
			return err
		}
	}
	if table, ok := altersTable(text); ok {
		g.alter, g.table = line, table
		return nil
	}
	if table, name, ok := commentsOnConstraint(text); ok && g.guards(table, name) {
		g.comment = line
		return g.endComment()
	}
	g.rows = strings.HasPrefix(text, "COPY ") && strings.HasSuffix(text, " FROM stdin;")
	return g.write(line)
}

func (g *keyGuard) guards(table engine.Object, name string) bool {
	return slices.ContainsFunc(g.keys, func(k OutsideKey) bool { return k.Table == table && k.Name == name })
}

// endComment writes the comment that is held if it is whole: its text is a
// string, which may go over lines and hold semicolons.
func (g *keyGuard) endComment() error {
	text := strings.TrimRight(g.comment, "\r\n")
	_, literal, _ := strings.Cut(text, " IS ")
	if !strings.HasSuffix(text, ";") || strings.Count(literal, "'")%2 == 1 {
		return nil
	}
	g.comment = ""
	return g.write(block(text, "  WHEN undefined_object THEN NULL;\n"))
}

// cannotPointAt are the errors of adding a foreign key to a table that is
// missing at the destination, or is there but cannot be pointed at: it has
// no such column or no unique key on it, another type, is a view, or the
// login may not refer to it.
const cannotPointAt = "undefined_table OR invalid_schema_name OR undefined_column OR invalid_foreign_key" +
	" OR datatype_mismatch OR wrong_object_type OR insufficient_privilege"

// guardKey is the statement that adds a foreign key, guarded. The second
// attempt has a guard of its own, as a partitioned table takes no foreign
// key that is NOT VALID before PostgreSQL 18.
func guardKey(statement string) string {
	handlers := "  WHEN " + cannotPointAt + " THEN NULL;\n"
	if !strings.HasSuffix(statement, " NOT VALID;") {
		handlers += "  WHEN foreign_key_violation THEN\nBEGIN\n" + strings.TrimSuffix(statement, ";") +
			" NOT VALID;\nEXCEPTION\n  WHEN wrong_object_type THEN NULL;\nEND;\n"
	}
	return block(statement, handlers)
}

// block is a statement run in a block of its own that handles its errors.
func block(statement, handlers string) string {
	body := "BEGIN\n" + statement + "\nEXCEPTION\n" + handlers + "END\n"
	tag := "$siphon$"
	for strings.Contains(body, tag) {
		tag = strings.TrimSuffix(tag, "$") + "x$"
	}
	return "DO " + tag + "\n" + body + tag + ";\n"
}

// altersTable reads the first line of an ALTER TABLE whose clause is on the
// next, as pg_dump writes those that add constraints.
func altersTable(line string) (engine.Object, bool) {
	rest, ok := strings.CutPrefix(line, "ALTER TABLE ")
	if !ok {
		return engine.Object{}, false
	}
	table, rest, ok := readTable(strings.TrimPrefix(rest, "ONLY "))
	return table, ok && rest == ""
}

// addsForeignKey reads the clause that adds a foreign key.
func addsForeignKey(line string) (name string, ok bool) {
	rest, ok := strings.CutPrefix(line, "    ADD CONSTRAINT ")
	if !ok {
		return "", false
	}
	name, rest, ok = readIdent(rest)
	return name, ok && strings.HasPrefix(rest, " FOREIGN KEY (") && strings.HasSuffix(rest, ";")
}

// commentsOnConstraint reads the start of a comment on a constraint.
func commentsOnConstraint(line string) (table engine.Object, name string, ok bool) {
	rest, ok := strings.CutPrefix(line, "COMMENT ON CONSTRAINT ")
	if !ok {
		return table, "", false
	}
	if name, rest, ok = readIdent(rest); !ok {
		return table, "", false
	}
	if rest, ok = strings.CutPrefix(rest, " ON "); !ok {
		return table, "", false
	}
	table, rest, ok = readTable(rest)
	return table, name, ok && strings.HasPrefix(rest, " IS ")
}

// readTable reads a table's name with its schema, as pg_dump writes every
// name.
func readTable(text string) (engine.Object, string, bool) {
	schema, rest, ok := readIdent(text)
	if !ok || !strings.HasPrefix(rest, ".") {
		return engine.Object{}, text, false
	}
	name, rest, ok := readIdent(rest[1:])
	return object(schema, name), rest, ok
}

// readIdent reads a name at the start of text, quoted or not.
func readIdent(text string) (name, rest string, ok bool) {
	if !strings.HasPrefix(text, `"`) {
		end := strings.IndexAny(text, ` .;("`)
		if end < 0 {
			end = len(text)
		}
		return text[:end], text[end:], end > 0
	}
	for i := 1; i < len(text); i++ {
		if text[i] != '"' {
			continue
		}
		if i+1 < len(text) && text[i+1] == '"' {
			i++
			continue
		}
		return strings.ReplaceAll(text[1:i], `""`, `"`), text[i+1:], true
	}
	return "", text, false
}

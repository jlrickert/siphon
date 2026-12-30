package postgres

import (
	"bufio"
	"io"
	"strings"
)

// timeoutSetting is a line pg_dump 17 and later write at the top of every
// dump. Servers before 17 do not know the setting and stop there.
const timeoutSetting = "SET transaction_timeout = 0;"

// emptySearchPath is how pg_dump has every name in a dump read as written,
// schema and all.
const emptySearchPath = "SELECT pg_catalog.set_config('search_path', '', false);"

// timeoutGuarded sets the same thing only where it exists.
const timeoutGuarded = "DO $$ BEGIN IF current_setting('server_version_num')::int >= 170000 THEN " +
	"PERFORM set_config('transaction_timeout', '0', false); END IF; END $$;"

// preamble reports whether a line can come before a dump's first statement
// that defines or removes something: blank lines, comments, psql's own
// commands and session settings.
func preamble(line string) bool {
	line = strings.TrimSpace(line)
	return line == "" ||
		strings.HasPrefix(line, "--") ||
		strings.HasPrefix(line, `\`) ||
		strings.HasPrefix(line, "SET ") ||
		strings.HasPrefix(line, "SELECT pg_catalog.set_config(")
}

// removal reports whether a statement is one of those --clean writes. They
// all come before the first CREATE.
func removal(statement string) bool {
	return strings.HasPrefix(statement, "DROP ") || (strings.HasPrefix(statement, "ALTER ") && strings.Contains(statement, " DROP "))
}

// guardRemoval has the server decide whether a constraint can be removed by
// itself. --clean also removes the keys of a partition, which are part of its
// partitioned table's and cannot be; those go with the partition, which is
// removed after them.
func guardRemoval(line string) string {
	statement := strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(statement, "ALTER TABLE ") || !strings.HasSuffix(statement, ";") {
		return line
	}
	_, clause, ok := readTable(strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(statement, "ALTER TABLE "), "IF EXISTS "), "ONLY "))
	if !ok || !strings.HasPrefix(clause, " DROP CONSTRAINT ") {
		return line
	}
	return block(statement, "  WHEN invalid_table_definition THEN NULL;\n")
}

// standIn starts a statement --clean writes among its removals for a view
// that needs a primary key (it groups by one): a view of the same columns
// that needs nothing, so the key can be dropped before the view is.
const standIn = "CREATE OR REPLACE VIEW "

// readStandIn reads the rest of a statement that starts with line and
// returns what has the same effect on any destination: one that has no such
// view has nothing to be done, and may lack the types of its columns, and
// one whose view has other columns takes no replacement with these.
func readStandIn(reader *bufio.Reader, line string) (string, error) {
	statement := line
	var err error
	for err == nil && (!strings.HasSuffix(strings.TrimRight(statement, "\r\n"), ";") || strings.Count(statement, `"`)%2 == 1) {
		var more string
		more, err = reader.ReadString('\n')
		statement += more
	}
	view, _, ok := readTable(strings.TrimPrefix(statement, standIn))
	if !ok {
		return statement, err
	}
	return "DO " + quoteLiteral(`
DECLARE
  definition text;
BEGIN
  SELECT 'CREATE OR REPLACE VIEW ' || c.oid::pg_catalog.regclass || ' AS SELECT ' ||
      pg_catalog.string_agg('NULL::' || pg_catalog.format_type(a.atttypid, a.atttypmod) ||
        CASE WHEN a.attcollation <> t.typcollation THEN ' COLLATE ' || a.attcollation::pg_catalog.regcollation ELSE '' END ||
        ' AS ' || pg_catalog.quote_ident(a.attname), ', ' ORDER BY a.attnum)
    INTO definition
    FROM pg_catalog.pg_class c
    JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
    JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
    WHERE c.oid = pg_catalog.to_regclass(`+quoteLiteral(qualified(view))+`) AND c.relkind = 'v'
    GROUP BY c.oid;
  IF definition IS NOT NULL THEN
    EXECUTE definition;
  END IF;
END
`) + ";\n", err
}

// readName reads on while a line of a removal ends inside a quoted name:
// a name may hold newlines, and the statement goes on after them. A quote
// in a name is written twice, so it leaves the count even.
func readName(reader *bufio.Reader, line string) (string, error) {
	if !strings.HasPrefix(line, "DROP ") && !strings.HasPrefix(line, "ALTER ") {
		return line, nil
	}
	open := strings.Count(line, `"`)%2 == 1
	for open {
		more, err := reader.ReadString('\n')
		line += more
		open = open != (strings.Count(more, `"`)%2 == 1)
		if err != nil {
			return line, err
		}
	}
	return line, nil
}

// foreignKey reports whether a line is the clause of an ALTER TABLE, as
// pg_dump writes it, that adds a foreign key and has the server check every
// row against it.
func foreignKey(line string) bool {
	return strings.HasPrefix(line, "    ADD CONSTRAINT ") && strings.Contains(line, " FOREIGN KEY (") &&
		strings.HasSuffix(line, ";") && !strings.HasSuffix(line, " NOT VALID;")
}

// What rewriteDump does besides fixing the opening settings.
const (
	headerOnly = iota
	// dropsOnly stops at the first statement that is not a removal, so what
	// is written only removes things. The dump's closing \unrestrict is
	// written in place of the rest.
	dropsOnly
	// removalsFirst is for a dump made with --clean that is loaded whole.
	removalsFirst
	// uncheckedKeys adds foreign keys as NOT VALID: in force for rows written
	// from then on, without checking the rows already there. It is for dumps
	// with no function bodies or rows in them, where a line that looks like
	// a foreign key is one.
	uncheckedKeys
	// rowsOnly also leaves the search path as the destination has it. The
	// rows of a dump name their tables with their schemas, so they load the
	// same; but rows alone go into tables that have triggers already, and a
	// trigger's function finds what it uses by the search path, as it does
	// for every other row written there.
	rowsOnly
)

// rewriteDump copies a pg_dump stream from r to w, rewriting the one opening
// setting older servers reject, and doing what mode says.
func rewriteDump(r io.Reader, w io.Writer, mode int) error {
	reader := bufio.NewReader(r)
	restrict := ""
	inPreamble := true
	cleans := mode == dropsOnly || mode == removalsFirst
	for {
		line, err := reader.ReadString('\n')
		if err == nil && cleans {
			line, err = readName(reader, line)
		}
		if line != "" {
			text := strings.TrimRight(line, "\r\n")
			switch {
			case inPreamble && text == timeoutSetting:
				line = timeoutGuarded + "\n"
			case inPreamble && mode == rowsOnly && text == emptySearchPath:
				line = ""
			case inPreamble && strings.HasPrefix(text, `\restrict `):
				restrict = strings.TrimPrefix(text, `\restrict `)
			case cleans && strings.HasPrefix(text, standIn):
				line, err = readStandIn(reader, line)
			case inPreamble && preamble(text):
			case cleans && removal(text):
				line = guardRemoval(line)
			case mode == removalsFirst && !strings.HasPrefix(text, "CREATE ") && !strings.HasPrefix(text, "COPY "):
			case mode == dropsOnly:
				if restrict != "" {
					if _, err := io.WriteString(w, `\unrestrict `+restrict+"\n"); err != nil {
						return err
					}
				}
				// Read the rest, so the tool can finish and report its own
				// errors instead of dying on a closed pipe.
				_, err := io.Copy(io.Discard, reader)
				return err
			case mode == uncheckedKeys:
				inPreamble = false
				if foreignKey(text) {
					line = strings.TrimSuffix(text, ";") + " NOT VALID;\n"
				}
			default:
				if _, err := io.WriteString(w, line); err != nil {
					return err
				}
				_, err := io.Copy(w, reader)
				return err
			}
			if _, err := io.WriteString(w, line); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// fixHeader copies a dump, making its opening settings acceptable to servers
// older than the pg_dump that wrote it.
func fixHeader(r io.Reader, w io.Writer) error { return rewriteDump(r, w, headerOnly) }

// keepSearchPath is fixHeader for a dump of rows alone, which also leaves
// the destination's search path as it is.
func keepSearchPath(r io.Reader, w io.Writer) error { return rewriteDump(r, w, rowsOnly) }

// keepDrops copies only the statements at the start of a dump made with
// --clean that remove what the rest of it would create.
func keepDrops(r io.Reader, w io.Writer) error { return rewriteDump(r, w, dropsOnly) }

// fixRemovals is fixHeader for a dump made with --clean.
func fixRemovals(r io.Reader, w io.Writer) error { return rewriteDump(r, w, removalsFirst) }

// uncheckKeys copies a dump of the post-data section, adding its foreign
// keys without checking the rows already loaded.
func uncheckKeys(r io.Reader, w io.Writer) error { return rewriteDump(r, w, uncheckedKeys) }

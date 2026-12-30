package mariadb

import (
	"bufio"
	"bytes"
	"io"
	"regexp"

	"github.com/jlrickert/siphon/engine"
)

// lineRewrite changes one line of a dump, its newline included. An empty
// result leaves the line out.
type lineRewrite func(line []byte) []byte

// eachLine is the rewrite that puts every line of a dump through changes,
// one after another; those that are nil change nothing, and with no other it
// is nil.
func eachLine(changes ...lineRewrite) engine.Rewrite {
	var used []lineRewrite
	for _, change := range changes {
		if change != nil {
			used = append(used, change)
		}
	}
	if len(used) == 0 {
		return nil
	}
	return func(r io.Reader, w io.Writer) error {
		reader := bufio.NewReaderSize(r, 64<<10)
		for {
			line, err := reader.ReadBytes('\n')
			for _, change := range used {
				line = change(line)
			}
			if len(line) > 0 {
				if _, err := w.Write(line); err != nil {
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
}

// definerClause matches a DEFINER clause as the server writes it, with the
// space before it: DEFINER=`user`@`host`, or a bare word for each part.
var definerClause = regexp.MustCompile("\\s+DEFINER\\s*=\\s*(`(?:[^`]|``)*`|'(?:[^']|'')*'|[\\w%.-]+)(@(`(?:[^`]|``)*`|'(?:[^']|'')*'|[\\w%.-]+))?")

var (
	prefixCreate  = []byte("CREATE")
	prefixComment = []byte("/*!")
	prefixColumn  = []byte("  `")
	wordDefiner   = []byte("DEFINER")
)

// stripDefiner takes the DEFINER clause off triggers, views, routines and
// events, so they are created as the user that loads the dump and do not
// depend on an account existing there.
//
// Only lines that begin a CREATE statement, bare or inside a versioned
// comment, are touched: the word may also appear in data and in routine
// bodies, which must come through unchanged.
func stripDefiner(line []byte) []byte {
	if (bytes.HasPrefix(line, prefixCreate) || bytes.HasPrefix(line, prefixComment)) && bytes.Contains(line, wordDefiner) {
		if loc := definerClause.FindIndex(line); loc != nil {
			return append(line[:loc[0]:loc[0]], line[loc[1]:]...)
		}
	}
	return line
}

// localSequences takes the name of the source's database off the sequences
// that columns take their values from. The server writes it with them
// (DEFAULT nextval(`db`.`name`)), so the copy of a table would go on using
// the source's sequence, or one that is not there. A column's definition is
// indented by two spaces, as no line with rows is.
func localSequences(database string) lineRewrite {
	named := regexp.MustCompile(`\b((?:next|last|set)val\()` + regexp.QuoteMeta(quoteIdent(database)) + `\.`)
	return func(line []byte) []byte {
		if bytes.HasPrefix(line, prefixColumn) {
			return named.ReplaceAll(line, []byte("$1"))
		}
		return line
	}
}

var setval = regexp.MustCompile(`^(DO|SELECT) SETVAL\(`)

// keepSetval leaves of a sequence's dump only what sets its value.
func keepSetval(line []byte) []byte {
	if setval.Match(line) {
		return line
	}
	return nil
}

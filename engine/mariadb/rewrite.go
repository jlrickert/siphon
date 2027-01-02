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

// account is a user's or a host's name as the server writes it in a DEFINER
// clause: in backticks, in the double quotes of a routine made with
// ANSI_QUOTES, or bare.
const account = "(?:`(?:[^`]|``)*`|\"(?:[^\"]|\"\")*\"|'(?:[^']|'')*'|[\\w%.-]+)"

// definerClause matches a DEFINER clause, with the space before it.
var definerClause = regexp.MustCompile(`\s+DEFINER\s*=\s*` + account + `(?:@` + account + `)?`)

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

// viewLine begins the line that makes a view: whole, or as older releases of
// the tool write it, the last of three versioned comments.
var viewLine = regexp.MustCompile("^(?:CREATE (?:ALGORITHM=\\w+ )?(?:DEFINER=" + account + "(?:@" + account + ")? )?(?:SQL SECURITY \\w+ )?|/\\*!\\d+ )VIEW `")

// localViews takes the name of the source's database off what a view uses. The
// server leaves it out by itself, but not for a view whose owner is gone: that
// one names its columns with it (`db`.`orders`.`id`), and would only load into
// a database of the same name. Strings and other names are passed over whole.
func localViews(database string) lineRewrite {
	quoted := quoteIdent(database) + "."
	token := regexp.MustCompile(`'(?:[^'\\]|\\.|'')*'|` + regexp.QuoteMeta(quoted) + "|`(?:[^`]|``)*`")
	return func(line []byte) []byte {
		if !bytes.Contains(line, []byte(quoted)) || !viewLine.Match(line) {
			return line
		}
		return token.ReplaceAllFunc(line, func(found []byte) []byte {
			if string(found) == quoted {
				return nil
			}
			return found
		})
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

package mariadb

import (
	"bufio"
	"bytes"
	"io"
	"regexp"
)

// definerClause matches a DEFINER clause as the server writes it, with the
// space before it: DEFINER=`user`@`host`, or a bare word for each part.
var definerClause = regexp.MustCompile("\\s+DEFINER\\s*=\\s*(`(?:[^`]|``)*`|'(?:[^']|'')*'|[\\w%.-]+)(@(`(?:[^`]|``)*`|'(?:[^']|'')*'|[\\w%.-]+))?")

var (
	prefixCreate  = []byte("CREATE")
	prefixComment = []byte("/*!")
	wordDefiner   = []byte("DEFINER")
)

// StripDefiner copies a dump from r to w without the DEFINER clauses of
// triggers, views, routines and events, so they are created as the user that
// loads the dump and do not depend on an account existing there.
//
// Only lines that begin a CREATE statement, bare or inside a versioned
// comment, are touched: the word may also appear in data and in routine
// bodies, which must come through unchanged.
func StripDefiner(r io.Reader, w io.Writer) error {
	reader := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if (bytes.HasPrefix(line, prefixCreate) || bytes.HasPrefix(line, prefixComment)) && bytes.Contains(line, wordDefiner) {
				if loc := definerClause.FindIndex(line); loc != nil {
					line = append(line[:loc[0]:loc[0]], line[loc[1]:]...)
				}
			}
			if _, werr := w.Write(line); werr != nil {
				return werr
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

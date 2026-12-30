// Package sqlclass reads a statement's first word. [IsWriteQuery] tells
// statements that plainly write from the rest: it saves a connection, and
// decides whether a statement is run for its rows or its effect. By [Keyword]
// an engine refuses a read-only query of a kind that could leave the server's
// read-only mode, on which read-only rests otherwise.
package sqlclass

import (
	"strings"
	"unicode"
)

// writeKeywords are SQL keywords that indicate a write (mutating) operation.
var writeKeywords = map[string]bool{
	"INSERT":   true,
	"UPDATE":   true,
	"DELETE":   true,
	"DROP":     true,
	"ALTER":    true,
	"CREATE":   true,
	"TRUNCATE": true,
	"REPLACE":  true,
	"RENAME":   true,
	"GRANT":    true,
	"REVOKE":   true,
}

// IsWriteQuery returns true if the SQL appears to be a write operation.
// It checks the first meaningful keyword after stripping leading whitespace
// and SQL comments. This is a best-effort classifier, not a SQL parser.
func IsWriteQuery(sql string) bool {
	return writeKeywords[Keyword(sql)]
}

// Transaction reports whether a statement whose Keyword is word begins or ends a
// transaction, or part of one.
func Transaction(word string) bool {
	switch word {
	case "BEGIN", "START", "COMMIT", "END", "ROLLBACK", "ABORT", "SAVEPOINT", "RELEASE":
		return true
	}
	return false
}

// Keyword is a statement's first word in upper case, past white space,
// comments and opening parentheses. It is empty for a statement that starts
// with anything else, and with a comment that one server ends elsewhere than
// another, or runs what is in: one with another inside (PostgreSQL nests them),
// one to the end of a line with a carriage return in it, and MariaDB's /*! */.
func Keyword(sql string) string {
	sql = stripLeadingComments(sql)
	for strings.HasPrefix(sql, "(") {
		sql = stripLeadingComments(sql[1:])
	}
	end := strings.IndexFunc(sql, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) })
	if end < 0 {
		end = len(sql)
	}
	return strings.ToUpper(sql[:end])
}

// stripLeadingComments removes leading white space and SQL comments (-- and
// /* */) from the input string.
func stripLeadingComments(s string) string {
	for {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "--") {
			// Single-line comment: skip to end of line.
			idx := strings.IndexByte(s, '\n')
			if idx < 0 || strings.Contains(strings.TrimSuffix(s[:idx], "\r"), "\r") {
				return ""
			}
			s = s[idx+1:]
		} else if strings.HasPrefix(s, "/*") && !strings.HasPrefix(s, "/*!") && !strings.HasPrefix(s, "/*M!") {
			// Block comment: skip to closing */.
			idx := strings.Index(s, "*/")
			if idx < 0 || strings.Contains(s[2:idx], "/*") {
				return ""
			}
			s = s[idx+2:]
		} else {
			return s
		}
	}
}

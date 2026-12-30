package postgres

import (
	"slices"
	"strings"

	"github.com/jlrickert/siphon/engine"
)

// entry is one thing a dump of definitions makes, as pg_dump divides it: a
// comment that names it and says its type, and the statements after it.
//
//	--
//	-- Name: orders; Type: TABLE; Schema: public; Owner: -
//	--
type entry struct {
	// typ is its type as pg_dump calls it (TABLE, FK CONSTRAINT). It is
	// empty for what comes before the first entry and after the last.
	typ        string
	statements []statement
}

// statement is one statement, with the comments and blank lines before it.
type statement struct {
	text   string
	tokens []token
}

type tokenKind int

const (
	tokenOther tokenKind = iota
	tokenIdent
	tokenString
)

// token is a name, a string or a single other character. Its text is
// without quotes.
type token struct {
	kind tokenKind
	text string
	// quoted is set for a name in quotes, which is no keyword.
	quoted bool
}

func (t token) is(text string) bool { return t.kind != tokenString && !t.quoted && t.text == text }

const (
	entryStart = "--\n-- Name: "
	entryEnd   = "--\n-- PostgreSQL database dump complete\n"
)

// readEntries divides a dump of definitions. What looks like the start of an
// entry inside a string or a function's body is not one, so the statements
// are read as the server reads them, with standard_conforming_strings on, as
// every dump sets it.
func readEntries(sql string) []entry {
	entries := []entry{{}}
	start := 0 // of the statement being read
	var tokens []token
	add := func(end int) {
		if end > start {
			last := &entries[len(entries)-1]
			last.statements = append(last.statements, statement{text: sql[start:end], tokens: tokens})
		}
		start, tokens = end, nil
	}
	for i := 0; i < len(sql); {
		rest := sql[i:]
		if len(tokens) == 0 && (i == 0 || sql[i-1] == '\n') {
			if strings.HasPrefix(rest, entryStart) {
				add(i)
				header, _, _ := strings.Cut(rest[len("--\n"):], "\n")
				entries = append(entries, entry{typ: entryType(header)})
				i += len("--\n") + len(header)
				continue
			}
			if strings.HasPrefix(rest, entryEnd) {
				add(i)
				entries = append(entries, entry{})
				i += len(entryEnd)
				continue
			}
			if rest[0] == '\\' { // a command to psql, which is its line
				i += lineEnd(rest)
				tokens = append(tokens, token{text: `\`})
				add(i)
				continue
			}
		}
		if skip := blank(rest); skip > 0 {
			i += skip
			continue
		}
		read, n := readToken(rest)
		tokens = append(tokens, read)
		i += n
		if read.is(";") {
			i += lineEndIfBlank(sql[i:])
			add(i)
		}
	}
	add(len(sql))
	return entries
}

// entryType reads the type out of an entry's line. Names come before it, and
// may hold anything, so it is found from the end.
func entryType(header string) string {
	for _, field := range []string{"; Owner: ", "; Schema: "} {
		if at := strings.LastIndex(header, field); at >= 0 {
			header = header[:at]
		}
	}
	if at := strings.LastIndex(header, "; Type: "); at >= 0 {
		return header[at+len("; Type: "):]
	}
	return "unknown"
}

func lineEnd(text string) int {
	if end := strings.IndexByte(text, '\n'); end >= 0 {
		return end + 1
	}
	return len(text)
}

// lineEndIfBlank is the rest of the line when nothing is on it.
func lineEndIfBlank(text string) int {
	end := lineEnd(text)
	if strings.TrimSpace(text[:end]) == "" {
		return end
	}
	return 0
}

// blank is the length of the white space or the comment text starts with.
func blank(text string) int {
	switch {
	case strings.ContainsRune(" \t\r\n\f\v", rune(text[0])):
		return 1
	case strings.HasPrefix(text, "--"):
		return lineEnd(text)
	case strings.HasPrefix(text, "/*"):
		depth := 0
		for i := 0; i < len(text); i++ {
			switch {
			case strings.HasPrefix(text[i:], "/*"):
				depth++
				i++
			case strings.HasPrefix(text[i:], "*/"):
				i++
				if depth--; depth == 0 {
					return i + 1
				}
			}
		}
		return len(text)
	}
	return 0
}

func identStart(c byte) bool {
	return c == '_' || c >= 0x80 || (c|0x20 >= 'a' && c|0x20 <= 'z')
}

func identPart(c byte) bool { return identStart(c) || c == '$' || (c >= '0' && c <= '9') }

// readToken reads the token at the start of text, which is neither blank nor
// a comment, and its length.
func readToken(text string) (token, int) {
	switch c := text[0]; {
	case c == '"':
		name, rest, ok := readIdent(text)
		if !ok {
			return token{kind: tokenIdent, quoted: true}, len(text)
		}
		return token{kind: tokenIdent, text: name, quoted: true}, len(text) - len(rest)
	case c == '\'':
		return readString(text, 0)
	case (c == 'E' || c == 'e') && strings.HasPrefix(text[1:], "'"):
		return readString(text, 1)
	case c == '$':
		end := 1
		for end < len(text) && identPart(text[end]) && text[end] != '$' {
			end++
		}
		if end < len(text) && text[end] == '$' && (end == 1 || identStart(text[1])) {
			tag := text[:end+1]
			body, _, closed := strings.Cut(text[len(tag):], tag)
			n := len(tag) + len(body)
			if closed {
				n += len(tag)
			}
			return token{kind: tokenString, text: body}, n
		}
	case identStart(c):
		end := 1
		for end < len(text) && identPart(text[end]) {
			end++
		}
		return token{kind: tokenIdent, text: text[:end]}, end
	case c >= '0' && c <= '9':
		end := 1
		for end < len(text) && identPart(text[end]) {
			end++
		}
		return token{text: text[:end]}, end
	}
	return token{text: text[:1]}, 1
}

// readString reads a string in quotes that starts after prefix. With one, a
// backslash in it escapes what follows.
func readString(text string, prefix int) (token, int) {
	var value strings.Builder
	for i := prefix + 1; i < len(text); i++ {
		switch {
		case prefix > 0 && text[i] == '\\' && i+1 < len(text):
			i++
			value.WriteByte(text[i])
		case text[i] != '\'':
			value.WriteByte(text[i])
		case i+1 < len(text) && text[i+1] == '\'':
			i++
			value.WriteByte('\'')
		default:
			return token{kind: tokenString, text: value.String()}, i + 1
		}
	}
	return token{kind: tokenString, text: value.String()}, len(text)
}

// starts reports whether the statement's first words are these.
func (s statement) starts(words ...string) bool {
	if len(s.tokens) < len(words) {
		return false
	}
	for i, word := range words {
		if !s.tokens[i].is(word) {
			return false
		}
	}
	return true
}

// after is the name that follows the word where it first comes, also after
// IF EXISTS, or "".
func (s statement) after(word string) string {
	at := slices.IndexFunc(s.tokens, func(t token) bool { return t.is(word) })
	if at < 0 {
		return ""
	}
	rest := s.tokens[at+1:]
	if len(rest) > 2 && rest[0].is("IF") && rest[1].is("EXISTS") {
		rest = rest[2:]
	}
	if len(rest) == 0 || rest[0].kind != tokenIdent {
		return ""
	}
	return rest[0].text
}

// mentions are what the statement names with its schema, as pg_dump writes
// every name, in order: also in a string that is read as a name
// ('public.numbers'::regclass). Names in the body of a function are not
// among them, as the server does not look for those when it makes one.
func (s statement) mentions() []engine.Object {
	var out []engine.Object
	for i := 0; i < len(s.tokens); i++ {
		switch t := s.tokens[i]; t.kind {
		case tokenIdent:
			if i+2 < len(s.tokens) && s.tokens[i+1].is(".") && s.tokens[i+2].kind == tokenIdent {
				out = append(out, object(t.text, s.tokens[i+2].text))
				i += 2
				for i+2 < len(s.tokens) && s.tokens[i+1].is(".") { // a column
					i += 2
				}
			}
		case tokenString:
			if o, ok := wholeName(t.text); ok && namesObject(s.tokens[i+1:]) {
				out = append(out, o)
			}
		}
	}
	return out
}

// namesObject reports whether what follows a string has it read as the name
// of something: ::regclass and its like, also after ::text).
func namesObject(next []token) bool {
	cast := func() (string, bool) {
		if len(next) < 3 || !next[0].is(":") || !next[1].is(":") || next[2].kind != tokenIdent {
			return "", false
		}
		name := next[2].text
		next = next[3:]
		return name, true
	}
	name, ok := cast()
	if ok && name == "text" && len(next) > 0 && next[0].is(")") {
		next = next[1:]
		name, ok = cast()
	}
	return ok && strings.HasPrefix(name, "reg")
}

// wholeName reads text that is a name with its schema and nothing else.
func wholeName(text string) (engine.Object, bool) {
	o, rest, ok := readTable(text)
	return o, ok && rest == ""
}

// anyMentions are mentions, and every string that could be a name, also in
// the strings of a DO block: for the statements siphon writes itself.
func (s statement) anyMentions() []engine.Object {
	var out []engine.Object
	for i := 0; i < len(s.tokens); i++ {
		t := s.tokens[i]
		if t.kind != tokenString {
			continue
		}
		if o, ok := wholeName(t.text); ok {
			out = append(out, o)
		} else if s.starts("DO") {
			for _, e := range readEntries(t.text) {
				for _, inner := range e.statements {
					inner.tokens = append([]token{{kind: tokenIdent, text: "DO"}}, inner.tokens...)
					out = append(out, inner.anyMentions()...)
				}
			}
		}
	}
	return append(out, s.mentions()...)
}

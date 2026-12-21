package agent

import (
	"net"
	"strconv"
	"strings"
	"unicode"
)

// Caller is the process on the other end of the agent's socket, as the
// operating system reports it: never as the process says it is. What the
// caller says about itself (the purpose of a request) is kept apart and
// shown as its own claim.
type Caller struct {
	// PID is the process, zero when unknown.
	PID int `json:"pid,omitempty"`
	// UID is the process's user, -1 when unknown.
	UID int `json:"uid"`
	// Command is its command line, empty when unknown.
	Command string `json:"command,omitempty"`
	// Parent is the command line of the process that started it, empty
	// when unknown: siphon run by an MCP server, or by a shell.
	Parent string `json:"parent,omitempty"`
}

// unknownCaller is a caller the system said nothing about.
var unknownCaller = Caller{UID: -1}

// String says who the caller is, for a person.
func (c Caller) String() string {
	if c.PID == 0 {
		return "an unknown process"
	}
	s := "process " + strconv.Itoa(c.PID)
	if c.Command != "" {
		s += " (" + c.Command + ")"
	}
	if c.Parent != "" {
		s += ", started by " + c.Parent
	}
	return s
}

// PeerCaller is the caller on the other end of conn, as far as the system
// says: SO_PEERCRED on Linux, LOCAL_PEERPID and LOCAL_PEERCRED on macOS,
// and then the process's command line. Fields the system does not give are
// left unknown.
func PeerCaller(conn net.Conn) Caller {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return unknownCaller
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return unknownCaller
	}
	c := unknownCaller
	_ = raw.Control(func(fd uintptr) { c = peerOf(int(fd)) })
	if c.PID > 0 {
		c.Command, c.Parent = commandLine(c.PID), ""
		if ppid := parentOf(c.PID); ppid > 1 {
			c.Parent = commandLine(ppid)
		}
	}
	return c
}

// maxShown is the most of one text a person is shown.
const maxShown = 400

// joinArgs writes a command line as a person reads it: arguments quoted
// when they hold anything but plain characters, so an argument cannot pass
// for several or carry a line of its own into the question.
func joinArgs(args []string) string {
	parts := make([]string, 0, len(args))
	for _, a := range args {
		if a == "" || strings.IndexFunc(a, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) || r == '"' || r == '\'' }) >= 0 {
			a = strconv.Quote(a)
		}
		parts = append(parts, a)
	}
	return shorten(strings.Join(parts, " "))
}

// plain makes text one line of printable characters, shortened: what a
// caller says is shown as it said it, and cannot lay itself out as the
// agent's own words.
func plain(text string) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, text)
	return shorten(strings.TrimSpace(text))
}

func shorten(s string) string {
	if len(s) <= maxShown {
		return s
	}
	cut := maxShown
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

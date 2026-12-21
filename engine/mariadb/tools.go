package mariadb

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jlrickert/siphon/engine"
)

// Codes of the notices ToolWarnings gives.
const (
	// NoticeToolOtherFamily: the dump tool is MySQL's and the server
	// MariaDB, or the other way round.
	NoticeToolOtherFamily = "tool-other-family"
	// NoticeToolOlder: the dump tool is of an older release than the
	// server.
	NoticeToolOlder = "tool-older"
)

var (
	// mariaVersion is the server release a MariaDB tool says it is from
	// ("from 13.1.2-MariaDB", "Distrib 10.11.6-MariaDB"); the "Ver" before
	// it is the client's own numbering.
	mariaVersion = regexp.MustCompile(`(\d+)\.(\d+)\.\d+-MariaDB`)
	anyVersion   = regexp.MustCompile(`(\d+)\.(\d+)\.\d+`)
)

// ToolWarnings says what is to be feared of dumping a server of
// serverVersion (its VERSION()) with a dump tool that printed toolVersion
// for --version: a tool of the other family (MySQL's against MariaDB, or
// the other way round), or of an older release than the server, may write
// what does not load or leave out what it does not know. A version it
// cannot read is no warning.
//
// It is an optional method of the engine. No contract asks for it: the
// caller that has found the dump tool runs it with --version and adds what
// this returns to the plan's notices.
func (*Engine) ToolWarnings(toolVersion, serverVersion string) []engine.Notice {
	toolVersion = strings.TrimSpace(toolVersion)
	toolIsMaria := strings.Contains(toolVersion, "MariaDB")
	serverIsMaria := strings.Contains(serverVersion, "MariaDB")
	if toolIsMaria != serverIsMaria {
		return []engine.Notice{{
			Code: NoticeToolOtherFamily, Subject: DumpTool,
			Text: fmt.Sprintf("the dump tool is from %s but the server is %s (%s); what it writes may not load",
				family(toolIsMaria), family(serverIsMaria), serverVersion),
		}}
	}
	pattern := anyVersion
	if toolIsMaria {
		pattern = mariaVersion
	}
	tool, server := pattern.FindStringSubmatch(toolVersion), anyVersion.FindStringSubmatch(serverVersion)
	if tool == nil || server == nil {
		return nil
	}
	toolMajor, _ := strconv.Atoi(tool[1])
	toolMinor, _ := strconv.Atoi(tool[2])
	serverMajor, _ := strconv.Atoi(server[1])
	serverMinor, _ := strconv.Atoi(server[2])
	if toolMajor < serverMajor || (toolMajor == serverMajor && toolMinor < serverMinor) {
		return []engine.Notice{{
			Code: NoticeToolOlder, Subject: DumpTool,
			Text: fmt.Sprintf("the dump tool (%s.%s) is older than the server (%s); what is newer may not be dumped correctly",
				tool[1], tool[2], serverVersion),
		}}
	}
	return nil
}

func family(maria bool) string {
	if maria {
		return "MariaDB"
	}
	return "MySQL"
}

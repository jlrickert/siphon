package mariadb

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
)

// mariaRelease is the server release a MariaDB program or server says it is
// from ("from 13.1.2-MariaDB", "Distrib 10.11.6-MariaDB"), and anyRelease
// MySQL's ("Ver 8.4.3", "Distrib 5.7.44"). The "Ver" before a Distrib is the
// client's own numbering, of two numbers.
var (
	mariaRelease = regexp.MustCompile(`\d+\.\d+\.\d+-MariaDB`)
	anyRelease   = regexp.MustCompile(`\d+\.\d+\.\d+`)
)

// series is the major and minor number of the release version is of.
func series(version string) []int {
	release := mariaRelease.FindString(version)
	if release == "" {
		release = anyRelease.FindString(version)
	}
	return enginekit.VersionNumbers(release, 2)
}

// Series is the major and minor version of a server.
func (*Engine) Series(serverVersion string) []int { return series(serverVersion) }

// CheckTool warns of a dump tool of the other family (MySQL's against
// MariaDB, or the other way round), or of an older release than the server:
// it may write what does not load, or leave out what it does not know.
func (*Engine) CheckTool(toolVersion, serverVersion string) []engine.Notice {
	toolIsMaria, serverIsMaria := strings.Contains(toolVersion, "MariaDB"), strings.Contains(serverVersion, "MariaDB")
	if toolIsMaria != serverIsMaria {
		return []engine.Notice{{
			Code: engine.NoticeToolOtherFamily, Subject: DumpTool,
			Text: fmt.Sprintf("the dump tool is from %s but the server is %s (%s); what it writes may not load",
				family(toolIsMaria), family(serverIsMaria), serverVersion),
		}}
	}
	tool, server := series(toolVersion), series(serverVersion)
	if tool == nil || server == nil || slices.Compare(tool, server) >= 0 {
		return nil
	}
	return []engine.Notice{{
		Code: engine.NoticeToolOlder, Subject: DumpTool,
		Text: fmt.Sprintf("the dump tool (%d.%d) is older than the server (%s); what is newer may not be dumped correctly",
			tool[0], tool[1], serverVersion),
	}}
}

func family(maria bool) string {
	if maria {
		return "MariaDB"
	}
	return "MySQL"
}

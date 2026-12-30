package enginekit

import "strings"

// excerptEdge is how much of each end of a long message Excerpt keeps.
const excerptEdge = 400

// Excerpt is what a planner's ReduceError reports when it does not
// recognise what a tool wrote. Such a message is usually a line or two and
// is kept whole. A long one may be quoting the statement that failed, rows
// and all, so only its two ends are kept: enough to see what kind of failure
// it was.
func Excerpt(stderr string) string {
	stderr = strings.TrimSpace(stderr)
	if len(stderr) <= 3*excerptEdge {
		return stderr
	}
	head := strings.ToValidUTF8(stderr[:excerptEdge], "")
	tail := strings.ToValidUTF8(stderr[len(stderr)-excerptEdge:], "")
	return head + " … " + tail
}

package enginekit

import (
	"regexp"
	"strconv"
)

var numbers = regexp.MustCompile(`\d+`)

// VersionNumbers returns the first n numbers of a version, wherever in the
// text they start, or nil when it has fewer.
func VersionNumbers(version string, n int) []int {
	found := numbers.FindAllString(version, n)
	if len(found) < n {
		return nil
	}
	out := make([]int, n)
	for i, digits := range found {
		out[i], _ = strconv.Atoi(digits)
	}
	return out
}

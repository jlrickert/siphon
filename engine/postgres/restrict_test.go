package postgres

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRestrict(t *testing.T) {
	long := strings.Repeat("x", 200<<10)
	for name, c := range map[string]struct{ in, want string }{
		"a dump": {
			"--\n-- PostgreSQL database dump\n--\n\n\\restrict k1\n\nSET a = 1;\nCREATE TABLE x ();\n\n--\n-- complete\n--\n\n\\unrestrict k1\n\n",
			"--\n-- PostgreSQL database dump\n--\n\n\nSET a = 1;\nCREATE TABLE x ();\n\n--\n-- complete\n--\n\n\n",
		},
		"only removals":      {"\\restrict k\nDROP TABLE x;\n\\unrestrict k\n", "DROP TABLE x;\n"},
		"nothing in it":      {"\\restrict k\n\\unrestrict k", ""},
		"no lock of its own": {"COPY x FROM stdin;\n1\n\\.\n", "COPY x FROM stdin;\n1\n\\.\n"},
		"empty":              {"", ""},
		"long":               {"\\restrict k\nCOPY x FROM stdin;\n" + long + "\n\\.\n\\unrestrict k\n", "COPY x FROM stdin;\n" + long + "\n\\.\n"},
		"a long first line":  {long + "\n\\restrict k\n", long + "\n\\restrict k\n"},
		// What is no dump's lock stays, for psql to refuse.
		"unlocked early":    {"\\restrict k\n\\unrestrict k\n\\! id\n" + long + "\n\\unrestrict k\n", "\\unrestrict k\n\\! id\n" + long + "\n"},
		"in the middle":     {"\\restrict k\nSELECT 1; \\unrestrict k\n", "SELECT 1; \\unrestrict k\n"},
		"locked twice":      {"\\restrict k\n\\restrict l\n", "\\restrict l\n"},
		"after a statement": {"CREATE TABLE x ();\n\\restrict k\n", "CREATE TABLE x ();\n\\restrict k\n"},
	} {
		t.Run(name, func(t *testing.T) {
			lock, got, _ := strings.Cut(rewritten(t, restrict, c.in), "\n")
			require.Regexp(t, regexp.MustCompile(`^\\restrict [A-Z2-7]{26}$`), lock)
			require.Equal(t, c.want, got)
			again, _, _ := strings.Cut(rewritten(t, restrict, c.in), "\n")
			require.NotEqual(t, lock, again)
		})
	}
}

package mariadb

import (
	"context"
	"database/sql"
	"regexp"
	"strings"

	"github.com/jlrickert/siphon/internal/enginekit"
)

// grant is one line of SHOW GRANTS: privileges of an account or role on
// everything (database and object are "*"), a database, or one thing in it.
type grant struct {
	to string
	// routine is set for privileges on one routine, which say nothing of the
	// others.
	routine          bool
	database, object string
	privileges       map[string]bool
}

// grants are what the user of a session may do, by itself and by the role it
// has.
type grants []grant

const grantName = "(\\*|`(?:[^`]|``)*`|\"(?:[^\"]|\"\")*\")"

var (
	grantLine    = regexp.MustCompile(`^GRANT (.+?) ON (?:(TABLE|PROCEDURE|FUNCTION|PACKAGE BODY|PACKAGE) )?` + grantName + `\.` + grantName + ` TO (\S+)`)
	grantColumns = regexp.MustCompile(`\s*\([^)]*\)`)
)

// readGrants reads what the user of db may do. A line it cannot read grants
// nothing, so at worst something is said to be missing that is not.
func readGrants(ctx context.Context, db enginekit.Statements) (grants, error) {
	var all grants
	err := each(ctx, db, "reading what the user may do", "SHOW GRANTS", func(rows *sql.Rows) error {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		if g, ok := parseGrant(line); ok {
			all = append(all, g)
		}
		return nil
	})
	return all, err
}

func parseGrant(line string) (grant, bool) {
	m := grantLine.FindStringSubmatch(line)
	if m == nil {
		return grant{}, false
	}
	g := grant{to: m[5], routine: m[2] != "" && m[2] != "TABLE", database: unquoteIdent(m[3]), object: unquoteIdent(m[4]), privileges: map[string]bool{}}
	for privilege := range strings.SplitSeq(grantColumns.ReplaceAllString(m[1], ""), ",") {
		g.privileges[strings.ToUpper(strings.TrimSpace(privilege))] = true
	}
	return g, true
}

// may reports whether one of privileges is the user's on all of database.
//
// For each account or role the server goes by the one grant that fits the
// database best, so a grant on its very name hides one on a pattern.
func (all grants) may(database string, privileges ...string) bool {
	exact := map[string]bool{}
	for _, g := range all {
		if g.object == "*" && !isPattern(g.database) && databasePattern(g.database).MatchString(database) {
			exact[g.to] = true
		}
	}
	for _, g := range all {
		switch {
		case g.routine || g.object != "*":
		case g.database == "*",
			databasePattern(g.database).MatchString(database) && (!isPattern(g.database) || !exact[g.to]):
			if g.has(privileges...) {
				return true
			}
		}
	}
	return false
}

// mayOn reports whether one of privileges is the user's on a table.
func (all grants) mayOn(database, table string, privileges ...string) bool {
	for _, g := range all {
		if !g.routine && g.database == database && g.object == table && g.has(privileges...) {
			return true
		}
	}
	return all.may(database, privileges...)
}

func (g grant) has(privileges ...string) bool {
	if g.privileges["ALL PRIVILEGES"] || g.privileges["ALL"] {
		return true
	}
	for _, privilege := range privileges {
		if g.privileges[privilege] {
			return true
		}
	}
	return false
}

// databasePattern matches the databases a grant's name stands for: % and _
// are wildcards in it, unless a backslash is before them.
func databasePattern(name string) *regexp.Regexp {
	var sb strings.Builder
	sb.WriteString("(?s)^")
	escaped := false
	for _, r := range name {
		switch {
		case escaped:
			sb.WriteString(regexp.QuoteMeta(string(r)))
			escaped = false
		case r == '\\':
			escaped = true
		case r == '%':
			sb.WriteString(".*")
		case r == '_':
			sb.WriteString(".")
		default:
			sb.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	sb.WriteString("$")
	return regexp.MustCompile(sb.String())
}

// isPattern reports whether a grant's database name has a wildcard.
func isPattern(name string) bool {
	return strings.ContainsAny(strings.NewReplacer(`\%`, "", `\_`, "").Replace(name), "%_")
}

package mariadb

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGrants(t *testing.T) {
	t.Parallel()
	read := func(lines ...string) grants {
		var all grants
		for _, line := range lines {
			if g, ok := parseGrant(line); ok {
				all = append(all, g)
			}
		}
		return all
	}
	for name, c := range map[string]struct {
		lines []string
		want  bool
	}{
		"nothing":            {[]string{"GRANT USAGE ON *.* TO `u`@`%` IDENTIFIED BY PASSWORD '*B69'"}, false},
		"another privilege":  {[]string{"GRANT SELECT, SHOW VIEW ON `shop`.* TO `u`@`%`"}, false},
		"on the database":    {[]string{"GRANT SELECT, EXECUTE ON `shop`.* TO `u`@`%`"}, true},
		"on another":         {[]string{"GRANT SELECT, EXECUTE ON `shop2`.* TO `u`@`%`"}, false},
		"on everything":      {[]string{"GRANT SELECT, EXECUTE ON *.* TO `u`@`%` WITH GRANT OPTION"}, true},
		"all":                {[]string{"GRANT ALL PRIVILEGES ON `shop`.* TO `u`@`%`"}, true},
		"old quotes":         {[]string{"GRANT ALL PRIVILEGES ON `shop`.* TO 'u'@'%'"}, true},
		"ANSI_QUOTES":        {[]string{`GRANT EXECUTE ON "shop".* TO "u"@"%"`}, true},
		"one routine":        {[]string{"GRANT SELECT ON `shop`.* TO `u`@`%`", "GRANT EXECUTE ON PROCEDURE `shop`.`p` TO `u`@`%`"}, false},
		"by a role":          {[]string{"GRANT `r` TO `u`@`%`", "GRANT USAGE ON *.* TO `u`@`%`", "GRANT EXECUTE ON `shop`.* TO `r`", "SET DEFAULT ROLE `r` FOR `u`@`%`"}, true},
		"by a pattern":       {[]string{"GRANT EXECUTE ON `sh%`.* TO `u`@`%`"}, true},
		"a pattern's escape": {[]string{"GRANT EXECUTE ON `sh\\_p`.* TO `u`@`%`"}, false},
		// As the server has it: the grant on the very name is the one it reads.
		"a pattern hidden":    {[]string{"GRANT SELECT ON `shop`.* TO `u`@`%`", "GRANT EXECUTE ON `sh%`.* TO `u`@`%`"}, false},
		"hidden for one only": {[]string{"GRANT SELECT ON `shop`.* TO `u`@`%`", "GRANT EXECUTE ON `sh%`.* TO `r`"}, true},
		"columns":             {[]string{"GRANT SELECT (`a`, `b`), EXECUTE ON `shop`.* TO `u`@`%`"}, true},
	} {
		require.Equal(t, c.want, read(c.lines...).may("shop", "EXECUTE", "ALTER ROUTINE"), name)
	}

	all := read("GRANT USAGE ON *.* TO `u`@`%`", "GRANT SELECT ON `mysql`.`proc` TO `u`@`%`", "GRANT SELECT, TRIGGER ON `shop`.`it``s` TO `u`@`%`")
	require.True(t, all.mayOn("mysql", "proc", "SELECT"))
	require.False(t, all.mayOn("mysql", "user", "SELECT"))
	require.True(t, all.mayOn("shop", "it`s", "TRIGGER"))
	require.False(t, all.may("shop", "TRIGGER"))
	require.True(t, read("GRANT SELECT ON *.* TO `u`@`%`").mayOn("mysql", "proc", "SELECT"))
}

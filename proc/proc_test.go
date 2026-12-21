package proc

import (
	"errors"
	"strings"
	"testing"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func TestFind(t *testing.T) {
	t.Parallel()
	look := func(name string) (string, error) {
		if name == "mariadb-dump" {
			return "/usr/bin/mariadb-dump", nil
		}
		return "", errors.New("not found")
	}

	path, err := Find("mariadb-dump", nil, nil, look)
	require.NoError(t, err)
	require.Equal(t, "/usr/bin/mariadb-dump", path)

	path, err = Find("mariadb-dump", nil, map[string]string{"mariadb-dump": "/opt/tools/dump"}, look)
	require.NoError(t, err)
	require.Equal(t, "/opt/tools/dump", path)

	_, err = Find("psql", nil, map[string]string{"mariadb-dump": "/opt/tools/dump"}, look)
	require.ErrorIs(t, err, ErrToolNotFound)
	require.ErrorContains(t, err, "psql")
}

func TestFind_Aliases(t *testing.T) {
	t.Parallel()
	installed := map[string]string{"mysql": "/usr/bin/mysql", "mariadb": "/usr/bin/mariadb"}
	look := func(name string) (string, error) {
		if path, ok := installed[name]; ok {
			return path, nil
		}
		return "", errors.New("not found")
	}

	// The canonical name first, then the aliases in order.
	path, err := Find("mariadb", []string{"mysql"}, nil, look)
	require.NoError(t, err)
	require.Equal(t, "/usr/bin/mariadb", path)
	path, err = Find("mariadb-dump", []string{"mysqldump", "mysql"}, nil, look)
	require.NoError(t, err)
	require.Equal(t, "/usr/bin/mysql", path)

	// An override under an alias's name is used, before the PATH.
	path, err = Find("mariadb", []string{"mysql"}, map[string]string{"mysql": "/opt/mysql"}, look)
	require.NoError(t, err)
	require.Equal(t, "/opt/mysql", path)

	_, err = Find("mariadb-dump", []string{"mysqldump"}, nil, look)
	require.ErrorIs(t, err, ErrToolNotFound)
	require.ErrorContains(t, err, "looked for mariadb-dump, mysqldump on the PATH")
}

func TestPrepare_ReplacesFileReferences(t *testing.T) {
	t.Parallel()
	call := engine.ToolCall{
		Tool: "mariadb-dump",
		Args: []string{"--defaults-file=" + engine.FileRef("src.cnf"), "--no-data", engine.FileRef("other")},
		Env:  []string{"PGPASSFILE=" + engine.FileRef("pgpass")},
	}
	files := Files{"src.cnf": "/tmp/x/src.cnf", "pgpass": "/tmp/x/pgpass"}
	cmd := Prepare(call, "/usr/bin/mariadb-dump", files)
	require.Equal(t, "/usr/bin/mariadb-dump", cmd.Path)
	require.Equal(t, "mariadb-dump", cmd.Name())
	// A reference to a file the plan does not have is left as it is.
	require.Equal(t, []string{"--defaults-file=/tmp/x/src.cnf", "--no-data", engine.FileRef("other")}, cmd.Args)
	require.Equal(t, []string{"PGPASSFILE=/tmp/x/pgpass"}, cmd.Env)
	// The planned call is not changed.
	require.Equal(t, "--defaults-file="+engine.FileRef("src.cnf"), call.Args[0])

	require.Nil(t, Prepare(engine.ToolCall{Tool: "x"}, "/x", nil).Env)
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	t.Parallel()
	var tail tailBuffer
	for range 1000 {
		_, _ = tail.Write([]byte("0123456789abcdef\n"))
	}
	_, _ = tail.Write([]byte("the end\n"))
	got := tail.String()
	require.LessOrEqual(t, len(got), tailLimit)
	require.True(t, strings.HasSuffix(got, "the end"))
}

func TestToolError(t *testing.T) {
	t.Parallel()
	cause := errors.New("exit status 2")
	err := error(&ToolError{Program: "psql", Err: cause, Stderr: "ERROR: relation missing"})
	require.EqualError(t, err, "psql: exit status 2: ERROR: relation missing")
	require.ErrorIs(t, err, cause)
	require.EqualError(t, &ToolError{Program: "psql", Err: cause}, "psql: exit status 2")
}

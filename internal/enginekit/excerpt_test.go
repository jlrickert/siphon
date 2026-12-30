package enginekit_test

import (
	"strings"
	"testing"

	"github.com/jlrickert/siphon/internal/enginekit"
	"github.com/stretchr/testify/require"
)

func TestExcerpt(t *testing.T) {
	t.Parallel()
	require.Equal(t, "mariadb-dump: Got error: 1045: Access denied", enginekit.Excerpt("\nmariadb-dump: Got error: 1045: Access denied\n"))

	long := "something failed in " + strings.Repeat("row-data ", 2000) + "at the end"
	got := enginekit.Excerpt(long)
	require.Less(t, len(got), 1300)
	require.True(t, strings.HasPrefix(got, "something failed in "))
	require.True(t, strings.HasSuffix(got, "at the end"))

	// A cut through a character leaves valid text.
	cut := enginekit.Excerpt(strings.Repeat("é", 5000))
	require.Equal(t, strings.ToValidUTF8(cut, "?"), cut)
}

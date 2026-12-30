package enginekit_test

import (
	"testing"

	"github.com/jlrickert/siphon/internal/enginekit"
	"github.com/stretchr/testify/require"
)

func TestVersionNumbers(t *testing.T) {
	t.Parallel()
	require.Equal(t, []int{11, 8}, enginekit.VersionNumbers("11.8.10-MariaDB-ubu2404", 2))
	require.Equal(t, []int{17}, enginekit.VersionNumbers("PostgreSQL 17.2 on aarch64", 1))
	require.Nil(t, enginekit.VersionNumbers("unknown", 1))
	require.Nil(t, enginekit.VersionNumbers("", 2))
}

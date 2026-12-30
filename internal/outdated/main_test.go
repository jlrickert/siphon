package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewestLike(t *testing.T) {
	t.Parallel()
	tags := []string{"11.8", "12.3", "13.1", "13.2-rc", "13", "9.9", "13.10", "latest", "1.27.5-trixie", "1.27.6-trixie", "1.28.0-alpine"}

	// Only tags of the same form count: a release candidate, a bare major
	// and another base image are different things.
	require.Equal(t, "13.10", newestLike("13.1", tags))
	require.Equal(t, "13.10", newestLike("11.8", tags))
	require.Equal(t, "13", newestLike("13", tags))
	require.Equal(t, "1.27.6-trixie", newestLike("1.27.5-trixie", tags))

	// A tag the registry does not list is left as it is.
	require.Equal(t, "7.7.7.7", newestLike("7.7.7.7", tags))
}

func TestVersionLess(t *testing.T) {
	t.Parallel()
	require.True(t, versionLess("3.9", "3.10"), "numbers compare as numbers")
	require.True(t, versionLess("1.27.5-trixie", "1.27.6-trixie"))
	require.False(t, versionLess("13.1", "13.1"))
	require.False(t, versionLess("13.1", "12.9"))
}

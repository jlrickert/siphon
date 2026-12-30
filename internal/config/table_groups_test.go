package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTableGroupPatterns(t *testing.T) {
	t.Parallel()
	include, exclude, err := (&TableGroup{Tables: []string{"users", "orders"}, Exclude: []string{"orders"}}).Patterns()
	require.NoError(t, err)
	require.Equal(t, []string{"users", "orders"}, include)
	require.Equal(t, []string{"orders"}, exclude)

	include, exclude, err = (&TableGroup{Match: ptr("^log_"), Exclude: []string{"log_debug"}}).Patterns()
	require.NoError(t, err)
	require.Equal(t, []string{"/^log_/"}, include)
	require.Equal(t, []string{"log_debug"}, exclude)

	_, _, err = (&TableGroup{Match: ptr("(")}).Patterns()
	require.ErrorContains(t, err, "invalid table group pattern")
}

func TestGroupPatterns(t *testing.T) {
	t.Parallel()
	cfg := &Config{TableGroups: map[string]*TableGroup{
		"core":  {Tables: []string{"users", "orders"}},
		"logs":  {Match: ptr("^log_"), Exclude: []string{"log_debug"}},
		"empty": {},
	}}

	include, exclude, err := cfg.GroupPatterns([]string{"core", "logs"})
	require.NoError(t, err)
	require.Equal(t, []string{"users", "orders", "/^log_/"}, include)
	require.Equal(t, []string{"log_debug"}, exclude)

	_, _, err = cfg.GroupPatterns([]string{"nope"})
	require.ErrorIs(t, err, ErrNoSuchGroup)
	_, _, err = cfg.GroupPatterns([]string{"empty"})
	require.ErrorContains(t, err, "names no tables")
	_, _, err = (*Config)(nil).GroupPatterns([]string{"core"})
	require.ErrorIs(t, err, ErrNoSuchGroup)
}

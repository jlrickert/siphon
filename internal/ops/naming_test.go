package ops

import (
	"testing"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func TestBackupName(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 10, 30, 15, 0, time.UTC)
	for _, tc := range []struct {
		format string
		target engine.Target
		want   string
	}{
		{"", engine.Target{Kind: engine.SQLite, Address: engine.Address{Path: "/data/app.db"}}, "sqlite-app.db-2026-12-21-10-30-15"},
		{"", engine.Target{Name: "prod", Kind: engine.MariaDB}, "prod-2026-12-21-10-30-15"},
		{"{{.Connection}}", engine.Target{Name: "../a  b/"}, "a_b"},
	} {
		got, err := backupName(tc.format, tc.target, now)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	for _, bad := range []string{"{{.Nope}}", "{{", "..."} {
		_, err := backupName(bad, engine.Target{Name: "x"}, now)
		require.ErrorContains(t, err, "backup_name_format", bad)
	}
}

func TestParseTime(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Time{
		"":                    {},
		"7d":                  now.AddDate(0, 0, -7),
		"36h":                 now.Add(-36 * time.Hour),
		"90m":                 now.Add(-90 * time.Minute),
		"2w":                  now.AddDate(0, 0, -14),
		"2026-12-01":          time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		"2026-12-01 08:30":    time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC),
		"2026-12-01T08:30:05": time.Date(2026, 12, 1, 8, 30, 5, 0, time.UTC),
	} {
		got, err := parseTime(value, now)
		require.NoError(t, err, value)
		require.True(t, want.Equal(got), "%s: %s, want %s", value, got, want)
	}
	for _, bad := range []string{"7x", "-3d", "soon", "d", "99999999d"} {
		_, err := parseTime(bad, now)
		require.Error(t, err, bad)
	}
}

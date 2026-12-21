package config

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExpandPath(t *testing.T) {
	t.Parallel()
	home := "/home/testuser"
	tests := []struct {
		name string
		in   string
		home string
		want string
	}{
		{"empty", "", home, ""},
		{"absolute", "/usr/local/bin", home, "/usr/local/bin"},
		{"relative", "data/local.db", home, "data/local.db"},
		{"tilde only", "~", home, home},
		{"tilde slash", "~/backups/nightly", home, filepath.Join(home, "backups/nightly")},
		{"tilde no slash", "~user", home, "~user"},
		{"dollar not expanded", "$HOME/backups", home, "$HOME/backups"},
		{"empty home", "~/data", "", "~/data"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, ExpandPath(tt.in, tt.home))
		})
	}
}

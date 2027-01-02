package configschema_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/jlrickert/siphon/internal/configschema"
	"github.com/stretchr/testify/require"
)

// The committed schema is the one the types make: go generate
// ./internal/configschema writes it again.
func TestSchema_IsGenerated(t *testing.T) {
	t.Parallel()
	want, err := configschema.Generate()
	require.NoError(t, err)
	got, err := os.ReadFile("../../schemas/siphon-config.json")
	require.NoError(t, err)
	require.Equal(t, string(want), string(got), "run go generate ./internal/configschema")
}

func TestSchema_Shape(t *testing.T) {
	t.Parallel()
	data, err := configschema.Generate()
	require.NoError(t, err)
	var schema struct {
		Properties map[string]any            `json:"properties"`
		Defs       map[string]map[string]any `json:"$defs"`
	}
	require.NoError(t, json.Unmarshal(data, &schema))
	for _, key := range []string{"default_connection", "connections", "backup_dir", "backup_name_format", "table_groups", "transfers"} {
		require.Contains(t, schema.Properties, key)
	}
	profile := schema.Defs["TransferProfile"]["properties"].(map[string]any)
	for _, key := range []string{"from", "to", "tables", "groups", "where", "data_only", "jobs", "on_error"} {
		require.Contains(t, profile, key)
	}
	// What only the command line gives is no profile's.
	for _, key := range []string{"dry_run", "backup_first", "profile", "from_ssh"} {
		require.NotContains(t, profile, key)
	}
	require.Contains(t, schema.Defs, "ConnectionConfig")
	require.Contains(t, schema.Defs, "SSHConfig")
	require.Contains(t, schema.Defs, "TableGroup")
}

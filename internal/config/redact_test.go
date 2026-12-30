package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRedacted(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfig([]byte("connections:\n  a: {url: 'mariadb://app@db/shop', password: hunter2}\n  b: {url: 'mariadb://app@db/shop', password_env: B_PW}\n  c: ~\n"))
	require.NoError(t, err)
	shown := cfg.Redacted()
	require.Equal(t, RedactedPassword, *shown.Connections["a"].Password)
	require.Equal(t, "B_PW", *shown.Connections["b"].PasswordEnv)
	require.Nil(t, shown.Connections["c"])
	require.Equal(t, "hunter2", *cfg.Connections["a"].Password, "the configuration is not changed")

	data, err := MarshalConfig(shown)
	require.NoError(t, err)
	require.NotContains(t, string(data), "hunter2")
	require.Nil(t, (*Config)(nil).Redacted())
}

func TestConfig_JSON(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfig([]byte("default_connection: a\ntransfers:\n  nightly: {from: a, to: b, tables: [orders]}\n"))
	require.NoError(t, err)
	data, err := json.Marshal(cfg)
	require.NoError(t, err)
	require.JSONEq(t, `{"default_connection":"a","transfers":{"nightly":{"from":"a","to":"b","tables":["orders"]}}}`, string(data))
}

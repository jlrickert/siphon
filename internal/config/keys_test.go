package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const publicKey = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"

func TestBackupKeys(t *testing.T) {
	t.Parallel()
	for config, want := range map[string]string{
		"encrypt_for: [" + publicKey + ", keys.txt]": "",
		"encrypt_for: []":                              "",
		"encrypt_for: ['']":                            "a key is empty",
		"encrypt_for: [age1x]":                         "damaged",
		"encrypt_for: [AGE-SECRET-KEY-1QQQQ]":          "holds a private key",
		"identity_file: ''":                            "is empty",
		"identity_env: ''":                             "names no environment variable",
		"identity_command: []":                         "names no program",
		"identity_file: a\nidentity_command: [cat, a]": "more than one way",
	} {
		_, err := ParseConfig([]byte(config))
		if want == "" {
			require.NoError(t, err, config)
			continue
		}
		require.ErrorContains(t, err, want, config)
		require.NotContains(t, err.Error(), "QQQQ")
	}
}

func TestMergeConfig_BackupKeys(t *testing.T) {
	t.Parallel()
	parse := func(text string) *Config {
		c, err := ParseConfig([]byte(text))
		require.NoError(t, err)
		return c
	}
	user := parse("encrypt_for: [a.txt, b.txt]\nidentity_env: KEY")
	merged := MergeConfig(user, parse("identity_command: [pass, key]"))
	require.Equal(t, []string{"a.txt", "b.txt"}, merged.EncryptFor)
	require.Nil(t, merged.IdentityEnv)
	require.Equal(t, []string{"pass", "key"}, merged.IdentityCommand)
	require.NoError(t, merged.Validate())
	require.Equal(t, []string{"c.txt"}, MergeConfig(user, parse("encrypt_for: [c.txt]")).EncryptFor)
	require.Empty(t, MergeConfig(user, parse("encrypt_for: []")).EncryptFor, "a tier can turn it off")
	require.Equal(t, "KEY", *MergeConfig(user, parse("encrypt_for: []")).IdentityEnv)
}

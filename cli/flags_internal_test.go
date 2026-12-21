package cli

import (
	"testing"
	"time"

	"github.com/jlrickert/siphon/ops"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

type inner struct {
	Deep string `json:"deep_one,omitempty" jsonschema:"a field of an embedded struct"`
}

type request struct {
	Name    string            `json:"name" flag:"-"`
	Text    string            `json:"text,omitempty" short:"x" jsonschema:"some text"`
	On      bool              `json:"on,omitempty"`
	Count   int               `json:"count,omitempty"`
	Big     int64             `json:"big,omitempty"`
	Wait    time.Duration     `json:"wait,omitempty"`
	Tables  []string          `json:"tables,omitempty" flag:"table" short:"t"`
	Columns []string          `json:"columns,omitempty" flag:",array"`
	Where   map[string]string `json:"where,omitempty"`
	Hidden  string            `json:"-"`
	inner
}

func TestBindRequest(t *testing.T) {
	t.Parallel()
	var req request
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	f := bindRequest(fs, &req)
	require.Nil(t, fs.Lookup("name"), "an argument is no flag")
	require.Nil(t, fs.Lookup("hidden"))
	require.Equal(t, "some text", fs.Lookup("text").Usage)

	require.NoError(t, fs.Parse([]string{
		"-x", "hello", "--on=false", "--count", "3", "--big", "9000000000", "--wait", "90s",
		"-t", "a,b", "--table", "c", "--columns", "x,y", "--columns", "z",
		"--where", "orders=id IN (1, 2)", "--where", "items=1=1", "--deep-one", "d",
	}))
	require.Equal(t, request{
		Text: "hello", Count: 3, Big: 9000000000, Wait: 90 * time.Second,
		Tables: []string{"a", "b", "c"}, Columns: []string{"x,y", "z"},
		Where: map[string]string{"orders": "id IN (1, 2)", "items": "1=1"},
		inner: inner{Deep: "d"},
	}, req)
	require.Equal(t, []string{"big", "columns", "count", "deep_one", "on", "tables", "text", "wait", "where"}, f.given(fs))

	require.Error(t, fs.Parse([]string{"--where", "no-equals"}))
}

// Every request the command line binds has a flag for each field that is
// not an argument.
func TestBindRequest_EveryRequest(t *testing.T) {
	t.Parallel()
	for _, req := range []any{
		&ops.PingRequest{}, &ops.InspectRequest{}, &ops.QueryRequest{}, &ops.TransferRequest{},
		&ops.BackupRequest{}, &ops.BackupExtractRequest{}, &ops.RestoreRequest{}, &ops.ConnAddRequest{},
		&ops.ConnRemoveRequest{}, &ops.ConfigEditRequest{}, &ops.SecretSetRequest{}, &ops.AgentRunRequest{},
	} {
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		require.NotPanics(t, func() { bindRequest(fs, req) })
	}
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	bindRequest(fs, &ops.TransferRequest{})
	for _, name := range []string{"from", "to", "from-ssh", "to-password-env", "profile", "table", "exclude", "group",
		"include", "skip", "only", "limit", "since", "until", "time-column", "where", "structure-only", "data-only",
		"append", "keep-definer", "snapshot", "lock", "create-database", "no-backup", "jobs", "chunk-rows",
		"on-error", "dry-run"} {
		require.NotNil(t, fs.Lookup(name), name)
	}
	require.Nil(t, fs.Lookup("given"))
	require.Equal(t, "n", fs.Lookup("dry-run").Shorthand)
}

func TestDescribeCommand(t *testing.T) {
	t.Parallel()
	root := &cobra.Command{Use: "siphon"}
	cmd := &cobra.Command{Use: "inspect", Run: func(*cobra.Command, []string) {}}
	var ssh string
	cmd.Flags().StringVar(&ssh, "ssh", "", "")
	root.AddCommand(cmd)
	root.SetArgs([]string{"inspect", "--ssh", "bastion", "prod:shop"})
	var line string
	cmd.Run = func(c *cobra.Command, args []string) { line = describeCommand(c, args) }
	require.NoError(t, root.Execute())
	require.Equal(t, "siphon inspect --ssh=bastion prod:shop", line)
}

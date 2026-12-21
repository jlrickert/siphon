package cli

import (
	"github.com/jlrickert/siphon/mcp"
	"github.com/spf13/cobra"
)

func newMCPCmd(app *App) *cobra.Command {
	var allowWrites bool
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve siphon's operations to an MCP client on standard input and output",
		Long: "Serve siphon's operations as Model Context Protocol tools, over standard\n" +
			"input and output: connections, conn_test, inspect, query, transfer,\n" +
			"backup_create, backup_list, backup_verify and restore.\n\n" +
			"A tool names configured connections only (NAME or NAME:DATABASE), and the\n" +
			"configuration is read again for every call.\n\n" +
			"The server only reads databases unless --allow-writes is given: SQL runs\n" +
			"read-only, and a transfer or restore can only be planned (dry_run). With it,\n" +
			"SQL is still read-only unless the call sets write. Taking a backup is always\n" +
			"allowed; it writes only a directory that does not exist yet.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			streams := app.Runtime.Stream()
			return mcp.Serve(cmd.Context(), o, mcp.Options{AllowWrites: allowWrites, Version: app.Build.Version}, streams.In, streams.Out)
		},
	}
	cmd.Flags().BoolVar(&allowWrites, "allow-writes", false, "let tools write to databases")
	return cmd
}

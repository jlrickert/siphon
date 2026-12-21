package cli

import (
	"github.com/jlrickert/siphon/ops"
	"github.com/spf13/cobra"
)

func newTransferCmd(app *App) *cobra.Command {
	var req ops.TransferRequest
	cmd := &cobra.Command{
		Use:   "transfer --from TARGET --to TARGET|FILE",
		Short: "Copy a database, or part of one, into another",
		Long: "Copy tables, views, triggers, routines and events from one database into\n" +
			"another of the same engine, with the engine's own client tools. Each table\n" +
			"taken is replaced in the destination, after what it held is backed up into\n" +
			"the backup directory (--no-backup does not).\n\n" +
			"--to may instead name a file ending in .sql, .sql.gz or .sql.zst, which is\n" +
			"written, and no destination database is needed.\n\n" +
			"Naming tables narrows the transfer to them: views are taken only when a\n" +
			"pattern matches them, and routines and events only with --include.\n\n" +
			"--profile takes the settings of a transfer profile of the configuration;\n" +
			"what the command line gives wins over it.\n\n" + targetHelp,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			v := app.newView(preparing(req.DryRun))
			defer v.Close()
			r, err := o.Transfer(cmd.Context(), app.invocationWith(v), req)
			v.Close()
			return app.finish(ops.OpTransfer, r, err)
		},
	}
	f := bindRequest(cmd.Flags(), &req)
	cmd.PreRun = func(cmd *cobra.Command, _ []string) { req.Given = f.given(cmd.Flags()) }
	cmd.MarkFlagsMutuallyExclusive("structure-only", "data-only", "append")
	completions := app.selectionCompletions()
	completions["from"] = app.connections()
	completions["to"] = app.connectionsOrFiles()
	complete(cmd, completions)
	return cmd
}

// preparing is what the live line says until a run's first step starts.
func preparing(dryRun bool) string {
	if dryRun {
		return "Connecting and planning…"
	}
	return "Connecting, reading the source and planning…"
}

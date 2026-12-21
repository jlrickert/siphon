package cli

import (
	"github.com/jlrickert/siphon/ops"
	"github.com/spf13/cobra"
)

func newInspectCmd(app *App) *cobra.Command {
	var req ops.InspectRequest
	cmd := &cobra.Command{
		Use:   "inspect [TARGET]",
		Short: "List what a database holds, or the databases of a server",
		Long: "List the tables, views, routines, triggers and events of a database. Rows\n" +
			"and sizes are the server's estimates. A connection without a database is\n" +
			"a server, and its databases are listed instead.\n\n" + targetHelp,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: app.connections(),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			req.Target = argument(args, 0)
			v := app.newView("")
			defer v.Close()
			r, err := o.Inspect(cmd.Context(), app.invocationWith(v), req)
			v.Close()
			return app.finish(ops.OpInspect, r, err)
		},
	}
	bindRequest(cmd.Flags(), &req)
	return cmd
}

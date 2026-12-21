package cli

import (
	"fmt"
	"io"

	"github.com/jlrickert/siphon/ops"
	"github.com/spf13/cobra"
)

func newConnCmd(app *App) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "conn",
		Aliases: []string{"connection", "connections"},
		Short:   "List, test, add and remove connections",
	}
	cmd.AddCommand(newConnListCmd(app), newConnTestCmd(app), newConnAddCmd(app), newConnRemoveCmd(app))
	return cmd
}

func newConnListCmd(app *App) *cobra.Command {
	var req ops.ConnListRequest
	return &cobra.Command{
		Use:   "list",
		Short: "List the configured connections, without passwords",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			r, err := o.ConnList(cmd.Context(), app.invocation(), req)
			return app.finish(ops.OpConnList, r, err)
		},
	}
}

func newConnTestCmd(app *App) *cobra.Command {
	var req ops.PingRequest
	cmd := &cobra.Command{
		Use:   "test [TARGET...]",
		Short: "Connect to targets and say which server answers",
		Long: "Connect to each target, through its SSH host when it has one, and report\n" +
			"the server's version. With no target, tests the default connection.\n\n" + targetHelp,
		ValidArgsFunction: app.connections(),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			req.Targets = args
			v := app.newView("")
			defer v.Close()
			r, err := o.Ping(cmd.Context(), app.invocationWith(v), req)
			v.Close()
			return app.finish(ops.OpPing, r, err)
		},
	}
	bindRequest(cmd.Flags(), &req)
	return cmd
}

func newConnAddCmd(app *App) *cobra.Command {
	var req ops.ConnAddRequest
	cmd := &cobra.Command{
		Use:   "add NAME [URL]",
		Short: "Add a connection to a configuration file",
		Long: "Add a connection to a configuration file (the user's by default), described\n" +
			"by a URL (mariadb://app@db:3306/shop) or by --engine and the address flags.\n\n" +
			"A password is never given on the command line: --password-env names the\n" +
			"environment variable that holds it, --secret the vault's entry.",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			req.Name, req.URL = args[0], argument(args, 1)
			r, err := o.ConnAdd(cmd.Context(), app.invocation(), req)
			return app.finishText(ops.OpConnAdd, r, err, func(out io.Writer) error {
				_, err := fmt.Fprintf(out, "Added %s to %s.\n", r.Name, r.File)
				return err
			})
		},
	}
	bindRequest(cmd.Flags(), &req)
	cmd.MarkFlagsMutuallyExclusive("project", "local")
	complete(cmd, map[string]cobra.CompletionFunc{"engine": fixed("mariadb", "postgresql", "sqlite")})
	return cmd
}

func newConnRemoveCmd(app *App) *cobra.Command {
	var req ops.ConnRemoveRequest
	cmd := &cobra.Command{
		Use:               "remove NAME",
		Aliases:           []string{"rm"},
		Short:             "Remove a connection from a configuration file",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: app.connections(),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			req.Name = args[0]
			r, err := o.ConnRemove(cmd.Context(), app.invocation(), req)
			return app.finishText(ops.OpConnRemove, r, err, func(out io.Writer) error {
				_, err := fmt.Fprintf(out, "Removed %s from %s.\n", r.Name, r.File)
				return err
			})
		},
	}
	bindRequest(cmd.Flags(), &req)
	cmd.MarkFlagsMutuallyExclusive("project", "local")
	return cmd
}

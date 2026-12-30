package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/jlrickert/siphon/internal/ops"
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
	return command(app, &cobra.Command{
		Use:   "list",
		Short: "List the configured connections, without passwords",
		Args:  cobra.NoArgs,
	}, call[ops.ConnListRequest, ops.ConnListResult]{
		op: ops.OpConnList,
		do: func(ctx context.Context, o *ops.Ops, req ops.ConnListRequest) (*ops.ConnListResult, error) {
			return o.ConnList(ctx, req)
		},
		text: func(out, _ io.Writer, r *ops.ConnListResult, _ error) error {
			if len(r.Connections) == 0 {
				_, err := fmt.Fprintln(out, "No connections configured.")
				return err
			}
			t := newTable(out, "NAME", "ENGINE", "ADDRESS", "DATABASE", "SSH", "PASSWORD", "MODE")
			for _, c := range r.Connections {
				mode, address := "", c.Address
				if c.ReadOnly {
					mode = "readonly"
				}
				if c.Problem != "" {
					address = "(" + c.Problem + ")"
				}
				t.row(c.Name, c.Engine, address, c.Database, c.SSH, c.Password, mode)
			}
			return t.Flush()
		},
	})
}

func newConnTestCmd(app *App) *cobra.Command {
	return command(app, &cobra.Command{
		Use:   "test [TARGET...]",
		Short: "Connect to targets and say which server answers",
		Long: "Connect to each target, through its SSH host when it has one, and report\n" +
			"the server's version. With no target, tests the default connection.\n\n" + targetHelp,
		ValidArgsFunction: app.connections(),
	}, call[ops.PingRequest, ops.PingResult]{
		op: ops.OpPing,
		args: func(_ *cobra.Command, args []string, req *ops.PingRequest) error {
			req.Targets = args
			return nil
		},
		do: func(ctx context.Context, o *ops.Ops, req ops.PingRequest) (*ops.PingResult, error) {
			return o.Ping(ctx, req)
		},
		text: func(out, _ io.Writer, r *ops.PingResult, _ error) error {
			t := newTable(out, "TARGET", "RESULT", "SERVER", "TIME", "VIA")
			for _, c := range r.Connections {
				target := c.Target
				if target == "" {
					target = "(default)"
				}
				if c.OK {
					t.row(target, "ok", fmt.Sprintf("%s %s", c.Engine, c.Version), c.Elapsed, c.Via)
				} else {
					t.row(target, "FAILED", ops.OneLine(c.Error.Message))
				}
			}
			return t.Flush()
		},
	})
}

func newConnAddCmd(app *App) *cobra.Command {
	cmd := command(app, &cobra.Command{
		Use:   "add NAME [URL]",
		Short: "Add a connection to a configuration file",
		Long: "Add a connection to a configuration file (the user's by default), described\n" +
			"by a URL (mariadb://app@db:3306/shop) or by --engine and the address flags.\n\n" +
			"A password is never given on the command line: --password-env names the\n" +
			"environment variable that holds it. A program that prints it\n" +
			"(password_command) is added with siphon config edit.",
		Args: cobra.RangeArgs(1, 2),
	}, call[ops.ConnAddRequest, ops.ConnChangeResult]{
		op: ops.OpConnAdd,
		args: func(_ *cobra.Command, args []string, req *ops.ConnAddRequest) error {
			req.Name, req.URL = args[0], argument(args, 1)
			return nil
		},
		do: func(ctx context.Context, o *ops.Ops, req ops.ConnAddRequest) (*ops.ConnChangeResult, error) {
			return o.ConnAdd(ctx, req)
		},
		text: func(out, _ io.Writer, r *ops.ConnChangeResult, _ error) error {
			_, err := fmt.Fprintf(out, "Added %s to %s.\n", r.Name, r.File)
			return err
		},
	})
	completions{"engine": cobra.FixedCompletions(engines(), noFiles)}.register(cmd)
	return exclusive(cmd, "project", "local")
}

func newConnRemoveCmd(app *App) *cobra.Command {
	return exclusive(command(app, &cobra.Command{
		Use:               "remove NAME",
		Aliases:           []string{"rm"},
		Short:             "Remove a connection from a configuration file",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: app.connections(),
	}, call[ops.ConnRemoveRequest, ops.ConnChangeResult]{
		op: ops.OpConnRemove,
		args: func(_ *cobra.Command, args []string, req *ops.ConnRemoveRequest) error {
			req.Name = args[0]
			return nil
		},
		do: func(ctx context.Context, o *ops.Ops, req ops.ConnRemoveRequest) (*ops.ConnChangeResult, error) {
			return o.ConnRemove(ctx, req)
		},
		text: func(out, _ io.Writer, r *ops.ConnChangeResult, _ error) error {
			_, err := fmt.Fprintf(out, "Removed %s from %s.\n", r.Name, r.File)
			return err
		},
	}), "project", "local")
}

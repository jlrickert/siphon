package cli

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/ops"
	"github.com/spf13/cobra"
)

func newConfigCmd(app *App) *cobra.Command {
	var req ops.ConfigShowRequest
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Show the configuration siphon reads, merged, without passwords",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			r, err := o.ConfigShow(cmd.Context(), app.invocation(), req)
			return app.finish(ops.OpConfigShow, r, err)
		},
	}
	cmd.AddCommand(newConfigEditCmd(app))
	return cmd
}

func newConfigEditCmd(app *App) *cobra.Command {
	var req ops.ConfigEditRequest
	cmd := &cobra.Command{
		Use:   "edit",
		Short: "Edit a configuration file, and write it only when it is valid",
		Long: "Edit a configuration file (the user's by default) in $VISUAL or $EDITOR.\n\n" +
			"The edit is made on a copy. It is written back only when the configuration\n" +
			"it makes, merged with the other files, is valid; at a terminal an edit that\n" +
			"is not can be edited again, and otherwise it is kept for the next edit.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			editor := app.opts.editor
			if editor == nil {
				editor = &runEditor{app: app}
			}
			r, err := o.ConfigEdit(cmd.Context(), app.invocation(), req, editor)
			return app.finish(ops.OpConfigEdit, r, err)
		},
	}
	bindRequest(cmd.Flags(), &req)
	cmd.MarkFlagsMutuallyExclusive("project", "local")
	return cmd
}

// runEditor edits in $VISUAL, $EDITOR, or the system's plain editor, at
// the terminal.
type runEditor struct{ app *App }

func (e *runEditor) Edit(ctx context.Context, path string) error {
	rt := e.app.Runtime
	argv := editorCommand(rt)
	stream := rt.Stream()
	editor := exec.CommandContext(ctx, argv[0], append(argv[1:], path)...)
	editor.Env = rt.Environ()
	editor.Stdin, editor.Stdout, editor.Stderr = stream.In, stream.Out, stream.Err
	if err := editor.Run(); err != nil {
		return fmt.Errorf("editor %s: %w", argv[0], err)
	}
	return nil
}

func (e *runEditor) Again(problem error) bool {
	_, _ = fmt.Fprintf(e.app.Console.Err(), "The edit is not valid:\n%s\n", problem)
	return e.app.Console.Confirm("Edit again?")
}

// editorCommand is the editor to run, as a program and its arguments.
func editorCommand(rt *toolkit.Runtime) []string {
	for _, name := range []string{"VISUAL", "EDITOR"} {
		if argv := strings.Fields(rt.Get(name)); len(argv) > 0 {
			return argv
		}
	}
	if runtime.GOOS == "windows" {
		return []string{"notepad"}
	}
	return []string{"vi"}
}

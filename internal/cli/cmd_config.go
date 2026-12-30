package cli

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/jlrickert/siphon/internal/ops"
	"github.com/spf13/cobra"
)

func newConfigCmd(app *App) *cobra.Command {
	cmd := command(app, &cobra.Command{
		Use:   "config",
		Short: "Show the configuration siphon reads, merged, without passwords",
		Args:  cobra.NoArgs,
	}, call[ops.ConfigShowRequest, ops.ConfigShowResult]{
		op: ops.OpConfigShow,
		do: func(ctx context.Context, o *ops.Ops, req ops.ConfigShowRequest) (*ops.ConfigShowResult, error) {
			return o.ConfigShow(ctx, req)
		},
		text: func(out, _ io.Writer, r *ops.ConfigShowResult, _ error) error {
			if len(r.Sources) == 0 {
				_, _ = fmt.Fprintln(out, "# no configuration files found")
			}
			for _, source := range r.Sources {
				_, _ = fmt.Fprintf(out, "# from %s\n", source)
			}
			data, err := r.YAML()
			if err == nil {
				_, err = out.Write(data)
			}
			return err
		},
	})
	cmd.AddCommand(newConfigEditCmd(app))
	return cmd
}

func newConfigEditCmd(app *App) *cobra.Command {
	return exclusive(command(app, &cobra.Command{
		Use:   "edit",
		Short: "Edit a configuration file, and write it only when it is valid",
		Long: "Edit a configuration file (the user's by default) in $VISUAL or $EDITOR.\n\n" +
			"The edit is made on a copy. It is written back only when the configuration\n" +
			"it makes, merged with the other files, is valid; at a terminal an edit that\n" +
			"is not can be edited again, and otherwise it is kept for the next edit.",
		Args: cobra.NoArgs,
	}, call[ops.ConfigEditRequest, ops.ConfigEditResult]{
		op: ops.OpConfigEdit,
		do: func(ctx context.Context, o *ops.Ops, req ops.ConfigEditRequest) (*ops.ConfigEditResult, error) {
			return o.ConfigEdit(ctx, req, app.editor)
		},
		text: func(out, _ io.Writer, r *ops.ConfigEditResult, failed error) error {
			did := "No changes to"
			switch {
			case failed != nil:
				return nil
			case r.Changed:
				did = "Wrote"
			}
			_, err := fmt.Fprintf(out, "%s %s.\n", did, r.File)
			return err
		},
	}), "project", "local")
}

// programEditor edits in $VISUAL, $EDITOR or vi, at the terminal.
type programEditor struct{ app *App }

func (e *programEditor) Edit(ctx context.Context, path string) error {
	rt := e.app.rt
	argv := []string{"vi"}
	for _, name := range []string{"EDITOR", "VISUAL"} {
		if words := strings.Fields(rt.Get(name)); len(words) > 0 {
			argv = words
		}
	}
	stream := rt.Stream()
	editor := exec.CommandContext(ctx, argv[0], append(argv[1:], path)...)
	editor.Env = rt.Environ()
	editor.Stdin, editor.Stdout, editor.Stderr = stream.In, stream.Out, stream.Err
	if err := editor.Run(); err != nil {
		return fmt.Errorf("editor %s: %w", argv[0], err)
	}
	return nil
}

func (e *programEditor) Again(problem error) bool {
	_, _ = fmt.Fprintf(e.app.console.err(), "The edit is not valid:\n%s\n", problem)
	return e.app.console.confirm("Edit again?")
}

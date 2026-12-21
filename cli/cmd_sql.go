package cli

import (
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/jlrickert/siphon/ops"
	"github.com/spf13/cobra"
)

func newSQLCmd(app *App) *cobra.Command {
	var (
		req    ops.QueryRequest
		file   string
		output string
	)
	cmd := &cobra.Command{
		Use:   "sql TARGET [SQL]",
		Short: "Run one SQL statement",
		Long: "Run one SQL statement on a database and print what it returns.\n\n" +
			"The statement is the second argument, the content of --file, or standard\n" +
			"input when the argument is \"-\".\n\n" +
			"With --read-only, or on a connection configured readonly, the server itself\n" +
			"refuses anything that writes: the statement runs in a transaction or session\n" +
			"that cannot.\n\n" + targetHelp,
		Args:              cobra.RangeArgs(1, 2),
		ValidArgsFunction: app.connections(),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			if !slices.Contains(ops.QueryFormats(), output) {
				return fmt.Errorf("--format must be table, csv or json, not %q", output)
			}
			req.Target = args[0]
			switch {
			case len(args) == 2 && file != "":
				return errors.New("give the statement as an argument or with --file, not both")
			case len(args) == 2 && args[1] == "-":
				data, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return fmt.Errorf("reading standard input: %w", err)
				}
				req.SQL = string(data)
			case len(args) == 2:
				req.SQL = args[1]
			case file != "":
				data, err := app.Runtime.ReadFile(file)
				if err != nil {
					return fmt.Errorf("--file: %w", err)
				}
				req.SQL = string(data)
			default:
				return errors.New(`no statement given: pass it as an argument, with --file, or as "-" to read standard input`)
			}
			v := app.newView("")
			defer v.Close()
			r, err := o.Query(cmd.Context(), app.invocationWith(v), req)
			v.Close()
			return app.finishText(ops.OpQuery, r, err, func(out io.Writer) error {
				errOut := app.Console.Err()
				if len(r.Columns) == 0 && output != "json" {
					// Nothing to tabulate: the statement ran for its effect.
					_, err := fmt.Fprintf(errOut, "%d rows affected\n", r.Affected)
					return err
				}
				if err := r.WriteRows(out, output); err != nil {
					return err
				}
				if r.Truncated {
					_, _ = fmt.Fprintf(errOut, "stopped after %d rows (--max-rows)\n", len(r.Rows))
				}
				return nil
			})
		},
	}
	bindRequest(cmd.Flags(), &req)
	cmd.Flags().StringVarP(&file, "file", "f", "", "read the statement from this file")
	cmd.Flags().StringVar(&output, "format", "table", "how rows are printed: table, csv or json")
	complete(cmd, map[string]cobra.CompletionFunc{"format": fixed(ops.QueryFormats()...)})
	return cmd
}

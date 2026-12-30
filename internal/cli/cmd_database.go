package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/jlrickert/siphon/internal/ops"
	"github.com/spf13/cobra"
)

func newInspectCmd(app *App) *cobra.Command {
	return command(app, &cobra.Command{
		Use:   "inspect [TARGET]",
		Short: "List what a database holds, or the databases of a server",
		Long: "List the tables, views, routines, triggers and events of a database. Rows\n" +
			"and sizes are the server's estimates. A connection without a database is\n" +
			"a server, and its databases are listed instead.\n\n" + targetHelp,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: app.connections(),
	}, call[ops.InspectRequest, ops.InspectResult]{
		op: ops.OpInspect,
		args: func(_ *cobra.Command, args []string, req *ops.InspectRequest) error {
			req.Target = argument(args, 0)
			return nil
		},
		do: func(ctx context.Context, o *ops.Ops, req ops.InspectRequest) (*ops.InspectResult, error) {
			return o.Inspect(ctx, req)
		},
		text: inspectText,
	})
}

func inspectText(out, _ io.Writer, r *ops.InspectResult, _ error) error {
	_, _ = fmt.Fprintln(out, strings.TrimSpace(fmt.Sprintf("%s  %s %s  %s", r.Target, r.Engine, r.Version, r.Database))+"\n")
	if r.Inventory == nil {
		if len(r.Databases) == 0 {
			_, err := fmt.Fprintln(out, "No databases.")
			return err
		}
		t := newTable(out, "DATABASE", "SIZE", "CHARSET", "COLLATION")
		for _, db := range r.Databases {
			t.row(db.Name, knownSize(db.Size), db.Charset, db.Collation)
		}
		return t.Flush()
	}
	t := newTable(out, "TYPE", "NAME", "ROWS", "SIZE", "DETAIL")
	for _, table := range r.Inventory.Tables {
		detail := ""
		if len(table.PrimaryKey) > 0 {
			detail = "pk " + strings.Join(table.PrimaryKey, ",")
		}
		t.row("table", table.Object, fmt.Sprintf("~%d", table.Rows), knownSize(table.Bytes), detail)
	}
	for _, v := range r.Inventory.Views {
		t.row("view", v, "", "", "")
	}
	for _, routine := range r.Inventory.Routines {
		t.row(routine.Type, routine.Object, "", "", "")
	}
	for _, trigger := range r.Inventory.Triggers {
		t.row("trigger", trigger.Object, "", "", "on "+trigger.Table.String())
	}
	for _, event := range r.Inventory.Events {
		t.row("event", event, "", "", "")
	}
	return t.Flush()
}

func newSQLCmd(app *App) *cobra.Command {
	var file, form string
	cmd := command(app, &cobra.Command{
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
	}, call[ops.QueryRequest, ops.QueryResult]{
		op: ops.OpQuery,
		args: func(_ *cobra.Command, args []string, req *ops.QueryRequest) (err error) {
			if !slices.Contains(rowFormats, form) {
				return fmt.Errorf("--format must be table, csv or json, not %q", form)
			}
			req.Target = args[0]
			req.SQL, err = app.statement(args[1:], file)
			return err
		},
		do: func(ctx context.Context, o *ops.Ops, req ops.QueryRequest) (*ops.QueryResult, error) {
			return o.Query(ctx, req)
		},
		text: func(out, errOut io.Writer, r *ops.QueryResult, _ error) error {
			if len(r.Columns) == 0 && form != "json" {
				// Nothing to tabulate: the statement ran for its effect.
				_, err := fmt.Fprintf(errOut, "%d rows affected\n", r.Affected)
				return err
			}
			if err := writeRows(out, form, r); err != nil {
				return err
			}
			if r.Truncated {
				_, _ = fmt.Fprintf(errOut, "stopped after %d rows (--max-rows)\n", len(r.Rows))
			}
			return nil
		},
	})
	cmd.Flags().StringVarP(&file, "file", "f", "", "read the statement from this file")
	cmd.Flags().StringVar(&form, "format", rowFormats[0], "how rows are printed: table, csv or json")
	return completions{"format": cobra.FixedCompletions(rowFormats, noFiles)}.register(cmd)
}

// statement is the SQL of a sql command: its argument, standard input for "-",
// or a file.
func (a *App) statement(args []string, file string) (string, error) {
	switch {
	case len(args) == 1 && file != "":
		return "", errors.New("give the statement as an argument or with --file, not both")
	case len(args) == 1 && args[0] == "-":
		data, err := io.ReadAll(a.rt.Stream().In)
		if err != nil {
			return "", fmt.Errorf("reading standard input: %w", err)
		}
		return string(data), nil
	case len(args) == 1:
		return args[0], nil
	case file != "":
		data, err := a.rt.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("--file: %w", err)
		}
		return string(data), nil
	}
	return "", errors.New(`no statement given: pass it as an argument, with --file, or as "-" to read standard input`)
}

// table writes rows in columns.
type table struct{ *tabwriter.Writer }

func newTable(out io.Writer, header ...any) table {
	t := table{tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)}
	t.row(header...)
	return t
}

func (t table) row(cells ...any) {
	for i, cell := range cells {
		if i > 0 {
			_, _ = fmt.Fprint(t, "\t")
		}
		_, _ = fmt.Fprint(t, cell)
	}
	_, _ = fmt.Fprintln(t)
}

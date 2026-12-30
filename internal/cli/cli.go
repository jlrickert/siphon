// Package cli is siphon's command line: it turns arguments into calls of
// package ops and prints what they return.
//
// Things to keep true:
//
//   - It decides nothing an operation decides. A command binds its flags to the
//     request of its operation (bindRequest), calls it, and prints the result
//     (add).
//   - Results go to standard output; progress, notices and errors to standard
//     error. With --json the result is the versioned envelope, and so is every
//     error, that of a command line that cannot be read included.
//   - A run that failed prints nothing that says it was done.
//   - A password is never read from arguments, and never printed.
package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/internal/ops"
	"github.com/spf13/cobra"
)

// Build is what the binary knows about itself.
type Build struct {
	// Version is the release, or "dev" for a build from a working tree.
	Version string
	// License is the full text of the license.
	License string
}

// Option changes how a run is made. Options are for tests: the binary gives
// none.
type Option func(*App)

// WithEditor is how config edit edits, instead of running $VISUAL or $EDITOR.
func WithEditor(e ops.Editor) Option { return func(a *App) { a.editor = e } }

// WithOps changes the options ops is made with, such as its engines.
func WithOps(change func(*ops.Options)) Option {
	return func(a *App) { a.changes = append(a.changes, change) }
}

// App is what every command shares. It is made once per run.
type App struct {
	rt      *toolkit.Runtime
	build   Build
	console console
	editor  ops.Editor
	changes []func(*ops.Options)

	configPath string
	asJSON     bool
	// printed: the envelope was written.
	printed bool
}

// ops returns the operations, for this run's configuration.
func (a *App) ops() (*ops.Ops, error) {
	o := ops.Options{Runtime: a.rt, ConfigPath: a.configPath, Interactive: a.console.interactive()}
	for _, change := range a.changes {
		change(&o)
	}
	return ops.New(o)
}

// Run executes one command line and reports its error on the runtime's error
// stream.
func Run(ctx context.Context, rt *toolkit.Runtime, build Build, args []string, options ...Option) error {
	if rt == nil {
		return errors.New("runtime is required")
	}
	if err := rt.Validate(); err != nil {
		return err
	}
	app := &App{rt: rt, build: build, console: console{rt}}
	app.editor = &programEditor{app}
	for _, option := range options {
		option(app)
	}
	root := newRootCmd(app)
	root.SetArgs(args)
	root.SetIn(rt.Stream().In)
	root.SetOut(app.console.out())
	root.SetErr(app.console.err())

	cmd, err := root.ExecuteContextC(ctx)
	if err == nil {
		return nil
	}
	// Flags are read in order, so one that is wrong can hide --json.
	if !app.printed && (app.asJSON || slices.Contains(args, "--json")) {
		_ = app.envelope(operation(cmd), nil, commandLineError(operation(cmd), err))
	}
	_, _ = fmt.Fprintf(app.console.err(), "Error: %s\n", err)
	return err
}

// commandLineError classifies an error that is no operation's: the command line
// itself is wrong, unless the error says it is something else.
func commandLineError(op string, err error) error {
	code := ops.CodeOf(err)
	if code == ops.CodeInternal {
		code = ops.CodeInvalid
	}
	return &ops.Error{Code: code, Op: op, Message: err.Error()}
}

// newRootCmd builds the siphon command and its subcommands.
func newRootCmd(app *App) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "siphon",
		Short:         "Transfer, back up and restore databases",
		Version:       app.build.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.PersistentFlags().StringVarP(&app.configPath, "config", "c", "", "read only this configuration file")
	cmd.PersistentFlags().BoolVar(&app.asJSON, "json", false, "print the result as JSON")
	_ = cmd.MarkPersistentFlagFilename("config", "yaml", "yml")
	cmd.AddCommand(
		newVersionCmd(app),
		newConnCmd(app),
		newConfigCmd(app),
		newInspectCmd(app),
		newSQLCmd(app),
		newTransferCmd(app),
		newBackupCmd(app),
		newRestoreCmd(app),
	)
	return cmd
}

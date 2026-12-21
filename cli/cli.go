// Package cli is siphon's command line: it turns arguments into calls of
// the ops package and prints what they return. It decides nothing an
// operation decides; a command binds its flags to an ops request, makes the
// call with this run's invocation, and renders the result as text or, with
// --json, as the versioned envelope.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/ops"
	"github.com/spf13/cobra"
)

// Build is what the binary knows about itself.
type Build struct {
	// Version is the release, or "dev" for a build from a working tree.
	Version string
	// License is the full text of the license.
	License string
}

// Option changes how a run is made. Options are for tests: the binary
// gives none.
type Option func(*options)

type options struct {
	readSecret func(prompt string) ([]byte, error)
	approver   broker.Approver
	editor     ops.Editor
	harden     func() error
	ops        []func(*ops.Options)
	executable func() (string, error)
}

// WithSecretReader stands in for the terminal that passphrases and
// passwords are read from.
func WithSecretReader(read func(prompt string) ([]byte, error)) Option {
	return func(o *options) { o.readSecret = read }
}

// WithApprover is who agent run asks, instead of a dialog or its terminal.
func WithApprover(a broker.Approver) Option { return func(o *options) { o.approver = a } }

// WithEditor is how config edit edits, instead of running $VISUAL or
// $EDITOR.
func WithEditor(e ops.Editor) Option { return func(o *options) { o.editor = e } }

// WithHarden replaces broker.Harden, which agent run calls first.
func WithHarden(harden func() error) Option { return func(o *options) { o.harden = harden } }

// WithOps changes the options ops is made with: engines, LookPath, the
// agent's sessions, a vault's cost.
func WithOps(change func(*ops.Options)) Option {
	return func(o *options) { o.ops = append(o.ops, change) }
}

// WithExecutable is the program agent start runs, instead of this one.
func WithExecutable(exe func() (string, error)) Option {
	return func(o *options) { o.executable = exe }
}

// App is what every command shares. It is made once per run.
type App struct {
	Runtime *toolkit.Runtime
	Build   Build
	Console *Console

	opts       options
	configPath string
	asJSON     bool
	// commandLine is the command being run, as siphon parsed it: what the
	// agent shows a person asked to approve a password.
	commandLine string

	ops *ops.Ops
}

// Ops returns the operations, made the first time they are needed.
func (a *App) Ops() (*ops.Ops, error) {
	if a.ops != nil {
		return a.ops, nil
	}
	o := ops.Options{Runtime: a.Runtime, ConfigPath: a.configPath}
	for _, change := range a.opts.ops {
		change(&o)
	}
	made, err := ops.New(o)
	if err != nil {
		return nil, err
	}
	a.ops = made
	return made, nil
}

// invocation is this run's: the command line, a person who can be asked
// when there is one, and what is shown while it waits. The command line is
// a person's, so it may write.
func (a *App) invocation() ops.Invocation {
	inv := ops.Invocation{
		CommandLine: a.commandLine,
		AllowWrites: true,
		Interactive: a.Console.Interactive(),
	}
	if a.Console.CanAsk() {
		inv.AskSecret = a.Console.AskSecret
	}
	return inv
}

// Run executes one command line and reports its error on the runtime's
// error stream.
func Run(ctx context.Context, rt *toolkit.Runtime, build Build, args []string, opts ...Option) error {
	if rt == nil {
		return errors.New("runtime is required")
	}
	if err := rt.Validate(); err != nil {
		return err
	}
	app := &App{Runtime: rt, Build: build}
	for _, opt := range opts {
		opt(&app.opts)
	}
	app.Console = newConsole(rt, app.opts.readSecret)

	streams := rt.Stream()
	cmd := NewRootCmd(app)
	cmd.SetArgs(args)
	cmd.SetIn(streams.In)
	cmd.SetOut(streams.Out)
	cmd.SetErr(streams.Err)

	err := cmd.ExecuteContext(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(streams.Err, "Error: %s\n", err)
	}
	return err
}

// NewRootCmd builds the siphon command and its subcommands.
func NewRootCmd(app *App) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "siphon",
		Short:         "Transfer, back up and restore databases",
		Version:       app.Build.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			app.commandLine = describeCommand(cmd, args)
			return nil
		},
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
		newSecretCmd(app),
		newAgentCmd(app),
		newMCPCmd(app),
	)
	return cmd
}

// executable is the program agent start runs.
func (a *App) executable() (string, error) {
	if a.opts.executable != nil {
		return a.opts.executable()
	}
	return os.Executable()
}

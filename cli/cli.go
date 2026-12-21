// Package cli is siphon's command line: it turns arguments into calls and
// prints what they return.
package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/spf13/cobra"
)

// Build is what the binary knows about itself.
type Build struct {
	// Version is the release, or "dev" for a build from a working tree.
	Version string
	// License is the full text of the license.
	License string
}

// App is what every command shares. It is made once per run.
type App struct {
	Runtime *toolkit.Runtime
	Build   Build
}

// Run executes one command line and reports its error on the runtime's error
// stream.
func Run(ctx context.Context, rt *toolkit.Runtime, build Build, args []string) error {
	if rt == nil {
		return errors.New("runtime is required")
	}
	if err := rt.Validate(); err != nil {
		return err
	}

	streams := rt.Stream()
	cmd := NewRootCmd(&App{Runtime: rt, Build: build})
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
	}
	cmd.AddCommand(newVersionCmd(app))
	return cmd
}

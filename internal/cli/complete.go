package cli

import (
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/ops"
	"github.com/spf13/cobra"
)

// completions are the values of flags, by the flag's name.
type completions map[string]cobra.CompletionFunc

// register registers those of the flags cmd has.
func (c completions) register(cmd *cobra.Command) *cobra.Command {
	for name, values := range c {
		if values != nil && cmd.Flags().Lookup(name) != nil {
			_ = cmd.RegisterFlagCompletionFunc(name, values)
		}
	}
	return cmd
}

// complete lists values for an argument or a flag, and files too when others
// says so. Nothing is connected to: only the configuration and the backup
// directory are read.
func (a *App) complete(others cobra.ShellCompDirective, list func(*cobra.Command, *ops.Ops) []string) cobra.CompletionFunc {
	return func(cmd *cobra.Command, _ []string, _ string) ([]cobra.Completion, cobra.ShellCompDirective) {
		o, err := a.ops()
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		return list(cmd, o), others
	}
}

const (
	noFiles  = cobra.ShellCompDirectiveNoFileComp
	andFiles = cobra.ShellCompDirectiveDefault
)

func (a *App) connections() cobra.CompletionFunc {
	return a.complete(noFiles, func(_ *cobra.Command, o *ops.Ops) []string { return o.ConnectionNames() })
}

func (a *App) backups() cobra.CompletionFunc {
	return a.complete(andFiles, func(cmd *cobra.Command, o *ops.Ops) []string { return o.BackupNames(cmd.Context()) })
}

// moves are the completions of the flags transfers, backups and restores share,
// for one that goes from from to to.
func (a *App) moves(from, to cobra.CompletionFunc) completions {
	kinds := cobra.FixedCompletions(ops.ObjectKinds(), noFiles)
	return completions{
		"from":     from,
		"to":       to,
		"group":    a.complete(noFiles, func(_ *cobra.Command, o *ops.Ops) []string { return o.GroupNames() }),
		"profile":  a.complete(noFiles, func(_ *cobra.Command, o *ops.Ops) []string { return o.ProfileNames() }),
		"include":  kinds,
		"skip":     kinds,
		"only":     kinds,
		"on-error": cobra.FixedCompletions(ops.OnErrorValues(), noFiles),
		"compress": cobra.FixedCompletions(ops.Compressions(), noFiles),
	}
}

// engines are the engines' names.
func engines() []string {
	var names []string
	for _, k := range engine.Kinds() {
		names = append(names, string(k))
	}
	return names
}

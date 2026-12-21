package cli

import (
	"github.com/spf13/cobra"

	"github.com/jlrickert/siphon/ops"
)

// completion lists values for an argument or a flag. Nothing is connected
// to: only the configuration and the backup directory are read.
func (a *App) completion(list func(*ops.Ops) []string) cobra.CompletionFunc {
	return func(*cobra.Command, []string, string) ([]cobra.Completion, cobra.ShellCompDirective) {
		o, err := a.Ops()
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		return list(o), cobra.ShellCompDirectiveNoFileComp
	}
}

// fixed completes a flag from a fixed list.
func fixed(values ...string) cobra.CompletionFunc {
	return func(*cobra.Command, []string, string) ([]cobra.Completion, cobra.ShellCompDirective) {
		return values, cobra.ShellCompDirectiveNoFileComp
	}
}

func (a *App) connections() cobra.CompletionFunc {
	return a.completion(func(o *ops.Ops) []string { return o.ConnectionNames() })
}

// connectionsOrFiles completes a connection, or a file path.
func (a *App) connectionsOrFiles() cobra.CompletionFunc {
	return func(*cobra.Command, []string, string) ([]cobra.Completion, cobra.ShellCompDirective) {
		o, err := a.Ops()
		if err != nil {
			return nil, cobra.ShellCompDirectiveDefault
		}
		return o.ConnectionNames(), cobra.ShellCompDirectiveDefault
	}
}

func (a *App) backups() cobra.CompletionFunc {
	return func(cmd *cobra.Command, _ []string, _ string) ([]cobra.Completion, cobra.ShellCompDirective) {
		o, err := a.Ops()
		if err != nil {
			return nil, cobra.ShellCompDirectiveError
		}
		return o.BackupNames(cmd.Context()), cobra.ShellCompDirectiveDefault
	}
}

// complete registers the completions of the flags a command has, by name;
// flags it does not have are passed over.
func complete(cmd *cobra.Command, funcs map[string]cobra.CompletionFunc) {
	for name, fn := range funcs {
		if cmd.Flags().Lookup(name) != nil {
			_ = cmd.RegisterFlagCompletionFunc(name, fn)
		}
	}
}

// selectionCompletions are those of the flags of ops.Selection, and of
// the flags every run shares.
func (a *App) selectionCompletions() map[string]cobra.CompletionFunc {
	kinds := fixed(ops.ObjectKinds()...)
	return map[string]cobra.CompletionFunc{
		"group":    a.completion(func(o *ops.Ops) []string { return o.GroupNames() }),
		"include":  kinds,
		"skip":     kinds,
		"only":     kinds,
		"on-error": fixed(ops.OnErrorValues()...),
		"compress": fixed(ops.Compressions()...),
		"profile":  a.completion(func(o *ops.Ops) []string { return o.ProfileNames() }),
	}
}

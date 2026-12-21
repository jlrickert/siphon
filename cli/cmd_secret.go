package cli

import (
	"github.com/jlrickert/siphon/ops"
	"github.com/spf13/cobra"
)

func newSecretCmd(app *App) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secret",
		Short: "Keep passwords in the vault, for the agent",
		Long: "The vault keeps passwords under one passphrase, each bound to the address of\n" +
			"the connection it is for. A connection names its entry with secret: NAME,\n" +
			"and the agent logs in for siphon, so siphon never holds the password.\n\n" +
			"The vault is SIPHON_VAULT, or vault in siphon's data directory.",
	}
	cmd.AddCommand(newSecretSetCmd(app), newSecretRemoveCmd(app), newSecretListCmd(app))
	return cmd
}

func newSecretSetCmd(app *App) *cobra.Command {
	var req ops.SecretSetRequest
	cmd := &cobra.Command{
		Use:   "set NAME --for CONNECTION",
		Short: "Keep a password in the vault, read from the terminal",
		Long: "Keep a password in the vault under NAME, bound to the address of\n" +
			"CONNECTION: its engine, server, user and SSH host. The agent logs in there\n" +
			"with it and nowhere else. The password and the vault's passphrase are read\n" +
			"from the terminal, never from arguments, the environment or a pipe.\n\n" +
			"--policy says when the agent asks you first: ask (every time), once (the\n" +
			"first time after each unlock) or allow (never: any program you run may\n" +
			"use it, an AI included).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			req.Name = args[0]
			r, err := o.SecretSet(cmd.Context(), app.invocation(), req)
			return app.finish(ops.OpSecretSet, r, err)
		},
	}
	bindRequest(cmd.Flags(), &req)
	_ = cmd.MarkFlagRequired("for")
	complete(cmd, map[string]cobra.CompletionFunc{"for": app.connections(), "policy": fixed(ops.Policies()...)})
	return cmd
}

func newSecretRemoveCmd(app *App) *cobra.Command {
	var req ops.SecretRemoveRequest
	return &cobra.Command{
		Use:     "remove NAME",
		Aliases: []string{"rm"},
		Short:   "Remove a password from the vault",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			req.Name = args[0]
			r, err := o.SecretRemove(cmd.Context(), app.invocation(), req)
			return app.finish(ops.OpSecretRemove, r, err)
		},
	}
}

func newSecretListCmd(app *App) *cobra.Command {
	var req ops.SecretListRequest
	return &cobra.Command{
		Use:   "list",
		Short: "List the vault's entries, without their passwords",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			r, err := o.SecretList(cmd.Context(), app.invocation(), req)
			return app.finish(ops.OpSecretList, r, err)
		},
	}
}

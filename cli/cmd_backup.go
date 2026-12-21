package cli

import (
	"github.com/jlrickert/siphon/ops"
	"github.com/spf13/cobra"
)

func newBackupCmd(app *App) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Back up a database, and list, verify and read backups",
		Long: "A backup is a directory: a file of SQL per step, compressed, and a manifest\n" +
			"of them with their checksums. Backups go into the backup directory\n" +
			"(backup_dir), named <connection>-<database>-<date>-<time> unless\n" +
			"backup_name_format says otherwise; a backup is named by that name or by its\n" +
			"directory.",
	}
	cmd.AddCommand(newBackupCreateCmd(app), newBackupListCmd(app), newBackupVerifyCmd(app), newBackupExtractCmd(app))
	return cmd
}

func newBackupCreateCmd(app *App) *cobra.Command {
	var req ops.BackupRequest
	cmd := &cobra.Command{
		Use:   "create --from TARGET",
		Short: "Back up a database, or part of one",
		Long: "Back up a database, or the tables, objects and rows chosen, into a new\n" +
			"directory. Only a whole backup of everything is not partial.\n\n" + targetHelp,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			v := app.newView(preparing(req.DryRun))
			defer v.Close()
			r, err := o.Backup(cmd.Context(), app.invocationWith(v), req)
			v.Close()
			return app.finish(ops.OpBackup, r, err)
		},
	}
	bindRequest(cmd.Flags(), &req)
	completions := app.selectionCompletions()
	completions["from"] = app.connections()
	complete(cmd, completions)
	return cmd
}

func newBackupListCmd(app *App) *cobra.Command {
	var req ops.BackupListRequest
	return &cobra.Command{
		Use:   "list [DIR]",
		Short: "List the backups in the backup directory, or in DIR",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			req.Dir = argument(args, 0)
			r, err := o.BackupList(cmd.Context(), app.invocation(), req)
			return app.finish(ops.OpBackupList, r, err)
		},
	}
}

func newBackupVerifyCmd(app *App) *cobra.Command {
	var req ops.BackupVerifyRequest
	return &cobra.Command{
		Use:               "verify BACKUP",
		Short:             "Check a backup's files against its manifest",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: app.backups(),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			req.Backup = args[0]
			r, err := o.BackupVerify(cmd.Context(), app.invocation(), req)
			return app.finish(ops.OpBackupVerify, r, err)
		},
	}
}

func newBackupExtractCmd(app *App) *cobra.Command {
	var req ops.BackupExtractRequest
	cmd := &cobra.Command{
		Use:   "extract BACKUP",
		Short: "Write a backup's SQL to standard output or a file",
		Long: "Write the SQL of a backup's files, in the order a restore loads them, to\n" +
			"standard output or to --output. The backup is verified first.",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: app.backups(),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			req.Backup = args[0]
			w := app.Console.Out()
			if req.Output != "" {
				w = nil
			} else if app.asJSON {
				// The SQL is the output; there is no room for an envelope.
				return errorf("--json needs --output: the SQL is written to standard output")
			}
			r, err := o.BackupExtract(cmd.Context(), app.invocation(), req, w)
			return app.finish(ops.OpBackupExtract, r, err)
		},
	}
	bindRequest(cmd.Flags(), &req)
	return cmd
}

func newRestoreCmd(app *App) *cobra.Command {
	var req ops.RestoreRequest
	cmd := &cobra.Command{
		Use:   "restore --from BACKUP --to TARGET",
		Short: "Load a backup into a database",
		Long: "Load a backup into a database. The backup is verified first, and a\n" +
			"database that holds anything is refused unless --force. A server named\n" +
			"without a database takes the backup's. Naming tables restores only them.\n\n" +
			targetHelp,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			v := app.newView(preparing(req.DryRun))
			defer v.Close()
			r, err := o.Restore(cmd.Context(), app.invocationWith(v), req)
			v.Close()
			return app.finish(ops.OpRestore, r, err)
		},
	}
	bindRequest(cmd.Flags(), &req)
	completions := app.selectionCompletions()
	completions["from"] = app.backups()
	completions["to"] = app.connections()
	complete(cmd, completions)
	return cmd
}

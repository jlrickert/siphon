package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/jlrickert/siphon/internal/ops"
	"github.com/spf13/cobra"
)

func newTransferCmd(app *App) *cobra.Command {
	cmd := command(app, &cobra.Command{
		Use:   "transfer --from TARGET --to TARGET|FILE",
		Short: "Copy a database, or part of one, into another",
		Long: "Copy tables, views, triggers, routines and events from one database into\n" +
			"another of the same engine, with the engine's own client tools. Each table\n" +
			"taken is replaced in the destination, and what it held is gone. --backup-first\n" +
			"backs that up into the backup directory first.\n\n" +
			"--to may instead name a file ending in .sql, .sql.gz or .sql.zst, which is\n" +
			"written, and no destination database is needed.\n\n" +
			"Naming tables narrows the transfer to them: views are taken only when a\n" +
			"pattern matches them, and routines and events only with --include.\n\n" +
			"--profile takes the settings of a transfer profile of the configuration;\n" +
			"what the command line gives wins over it.\n\n" + targetHelp,
		Args: cobra.NoArgs,
	}, call[ops.TransferRequest, ops.TransferResult]{
		op: ops.OpTransfer,
		do: func(ctx context.Context, o *ops.Ops, req ops.TransferRequest) (*ops.TransferResult, error) {
			v := app.newView()
			defer v.close()
			return o.Transfer(ctx, req, v.onEvent)
		},
		text: transferText,
	})
	files := app.complete(andFiles, func(_ *cobra.Command, o *ops.Ops) []string { return o.ConnectionNames() })
	return app.moves(app.connections(), files).register(cmd)
}

func transferText(out, errOut io.Writer, r *ops.TransferResult, failed error) error {
	notices(errOut, r.Report)
	if r.Recovery != nil && r.Recovery.Taken {
		// After a failure too: that is when it is needed.
		defer func() { _, _ = fmt.Fprintf(errOut, "What %s held is backed up in %s.\n", r.To, r.Recovery.Dir) }()
	}
	switch {
	case failed != nil:
		return nil
	case !r.DryRun:
		_, err := fmt.Fprintf(out, "Copied %s into %s: %d steps, %s in %s.\n", r.From, r.To, len(r.Steps), sizeOf(r.Bytes), r.Elapsed)
		return err
	}
	_, _ = fmt.Fprintf(out, "Would copy %s into %s.\n", r.From, r.To)
	return plan(out, r.Report)
}

func newBackupCmd(app *App) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Back up a database, and list, verify and read backups",
		Long: "A backup is a directory: a file of SQL per step, compressed, and a manifest\n" +
			"of them with their checksums. Backups go into the backup directory\n" +
			"(backup_dir), named <connection>-<database>-<date>-<time> unless\n" +
			"backup_name_format says otherwise; a backup is named by that name or by its\n" +
			"directory.\n\n" +
			"Backups are encrypted with age for the public keys in encrypt_for, if any.\n" +
			"Reading one takes a private key that belongs to one of those: identity_file,\n" +
			"identity_env or identity_command in the configuration, or --identity.",
	}
	cmd.AddCommand(newBackupCreateCmd(app), newBackupListCmd(app), newBackupVerifyCmd(app), newBackupExtractCmd(app))
	return cmd
}

func newBackupCreateCmd(app *App) *cobra.Command {
	cmd := command(app, &cobra.Command{
		Use:   "create --from TARGET",
		Short: "Back up a database, or part of one",
		Long: "Back up a database, or the tables, objects and rows chosen, into a new\n" +
			"directory. Only a whole backup of everything is not partial.\n\n" + targetHelp,
		Args: cobra.NoArgs,
	}, call[ops.BackupRequest, ops.BackupResult]{
		op: ops.OpBackup,
		do: func(ctx context.Context, o *ops.Ops, req ops.BackupRequest) (*ops.BackupResult, error) {
			v := app.newView()
			defer v.close()
			return o.Backup(ctx, req, v.onEvent)
		},
		text: func(out, errOut io.Writer, r *ops.BackupResult, failed error) error {
			notices(errOut, r.Report)
			switch {
			case failed != nil:
				return nil
			case !r.DryRun:
				_, err := fmt.Fprintf(out, "Backed up %s into %s%s: %d files, %s, in %s.\n", r.From, r.Dir, encrypted(r.Encrypted), r.Backup.Files, sizeOf(r.Backup.Size), r.Elapsed)
				return err
			}
			_, _ = fmt.Fprintf(out, "Would back up %s into %s%s.\n", r.From, r.Dir, encrypted(r.Encrypted))
			return plan(out, r.Report)
		},
	})
	return app.moves(app.connections(), nil).register(cmd)
}

func encrypted(yes bool) string {
	if yes {
		return ", encrypted"
	}
	return ""
}

func newBackupListCmd(app *App) *cobra.Command {
	return command(app, &cobra.Command{
		Use:   "list [DIR]",
		Short: "List the backups in the backup directory, or in DIR",
		Long: "List the backups in the backup directory, or in DIR. One that is encrypted\n" +
			"for other keys than yours is locked, and one that cannot be read damaged.",
		Args: cobra.MaximumNArgs(1),
	}, call[ops.BackupListRequest, ops.BackupListResult]{
		op: ops.OpBackupList,
		args: func(_ *cobra.Command, args []string, req *ops.BackupListRequest) error {
			req.Dir = argument(args, 0)
			return nil
		},
		do: func(ctx context.Context, o *ops.Ops, req ops.BackupListRequest) (*ops.BackupListResult, error) {
			return o.BackupList(ctx, req)
		},
		text: backupListText,
	})
}

func newBackupVerifyCmd(app *App) *cobra.Command {
	return command(app, &cobra.Command{
		Use:               "verify BACKUP",
		Short:             "Check a backup's files against its manifest",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: app.backups(),
	}, call[ops.BackupVerifyRequest, ops.BackupVerifyResult]{
		op: ops.OpBackupVerify,
		args: func(_ *cobra.Command, args []string, req *ops.BackupVerifyRequest) error {
			req.Backup = args[0]
			return nil
		},
		do: func(ctx context.Context, o *ops.Ops, req ops.BackupVerifyRequest) (*ops.BackupVerifyResult, error) {
			return o.BackupVerify(ctx, req)
		},
		text: func(out, _ io.Writer, r *ops.BackupVerifyResult, _ error) error {
			_, err := fmt.Fprintf(out, "%s is whole: %d files, %s, every one as its manifest says.\n", r.Dir, r.Files, sizeOf(r.Size))
			return err
		},
	})
}

func newBackupExtractCmd(app *App) *cobra.Command {
	return command(app, &cobra.Command{
		Use:   "extract BACKUP",
		Short: "Write a backup's SQL to standard output or a file",
		Long: "Write the SQL of a backup's files, in the order a restore loads them, to\n" +
			"standard output or to --output. The backup is verified first.",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: app.backups(),
	}, call[ops.BackupExtractRequest, ops.BackupExtractResult]{
		op: ops.OpBackupExtract,
		args: func(_ *cobra.Command, args []string, req *ops.BackupExtractRequest) error {
			req.Backup = args[0]
			if app.asJSON && req.Output == "" {
				return fmt.Errorf("--json needs --output: the SQL is written to standard output")
			}
			return nil
		},
		do: func(ctx context.Context, o *ops.Ops, req ops.BackupExtractRequest) (*ops.BackupExtractResult, error) {
			return o.BackupExtract(ctx, req, app.console.out())
		},
		text: func(out, _ io.Writer, r *ops.BackupExtractResult, failed error) error {
			if r.Output == "" || failed != nil {
				return nil
			}
			_, err := fmt.Fprintf(out, "Wrote %s of SQL to %s.\n", sizeOf(r.Bytes), r.Output)
			return err
		},
	})
}

func newRestoreCmd(app *App) *cobra.Command {
	cmd := command(app, &cobra.Command{
		Use:   "restore --from BACKUP --to TARGET",
		Short: "Load a backup into a database",
		Long: "Load a backup into a database. The backup is verified first, and a\n" +
			"database that holds anything is refused unless --force. A server named\n" +
			"without a database takes the backup's. Naming tables restores only them.\n\n" +
			targetHelp,
		Args: cobra.NoArgs,
	}, call[ops.RestoreRequest, ops.RestoreResult]{
		op: ops.OpRestore,
		do: func(ctx context.Context, o *ops.Ops, req ops.RestoreRequest) (*ops.RestoreResult, error) {
			v := app.newView()
			defer v.close()
			return o.Restore(ctx, req, v.onEvent)
		},
		text: func(out, errOut io.Writer, r *ops.RestoreResult, failed error) error {
			notices(errOut, r.Report)
			switch {
			case failed != nil:
				return nil
			case !r.DryRun:
				_, err := fmt.Fprintf(out, "Restored %s into %s: %d steps, %s in %s.\n", r.Backup.Name, r.To, len(r.Steps), sizeOf(r.Bytes), r.Elapsed)
				return err
			}
			_, _ = fmt.Fprintf(out, "Would restore %s into %s.\n", r.Backup.Name, r.To)
			return plan(out, r.Report)
		},
	})
	return app.moves(app.backups(), app.connections()).register(cmd)
}

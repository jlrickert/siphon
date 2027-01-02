package ops

import (
	"context"
	"fmt"
	"strings"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/config"
)

// TransferRequest copies a database, or part of one, into another of the same
// engine or into a SQL file. It is also what a transfer profile (transfers: in
// the configuration) holds: every field with a yaml key.
type TransferRequest struct {
	From string `json:"from,omitempty" yaml:"from,omitempty" jsonschema:"the source: NAME, NAME:DATABASE or a URL"`
	To   string `json:"to,omitempty" yaml:"to,omitempty" jsonschema:"the destination: NAME, NAME:DATABASE or a URL, or a file ending in .sql, .sql.gz or .sql.zst to write"`

	FromSSH         string `json:"from_ssh,omitempty" yaml:"-" jsonschema:"reach the source through this SSH host: [user@]host[:port]"`
	FromPasswordEnv string `json:"from_password_env,omitempty" yaml:"-" jsonschema:"the environment variable that holds the source's password"`
	ToSSH           string `json:"to_ssh,omitempty" yaml:"-" jsonschema:"reach the destination through this SSH host: [user@]host[:port]"`
	ToPasswordEnv   string `json:"to_password_env,omitempty" yaml:"-" jsonschema:"the environment variable that holds the destination's password"`

	// Profile names a transfer profile, whose settings fill in what the
	// request does not give.
	Profile string `json:"profile,omitempty" yaml:"-" jsonschema:"a transfer profile of the configuration; what the request gives wins over it"`

	Selection `yaml:",inline"`

	StructureOnly  bool   `json:"structure_only,omitempty" yaml:"structure_only,omitempty" jsonschema:"create the objects without their rows"`
	DataOnly       bool   `json:"data_only,omitempty" yaml:"data_only,omitempty" jsonschema:"replace the rows of tables that exist, and nothing else"`
	Append         bool   `json:"append,omitempty" yaml:"append,omitempty" jsonschema:"add the rows to those the tables hold, and nothing else"`
	KeepDefiner    bool   `json:"keep_definer,omitempty" yaml:"keep_definer,omitempty" jsonschema:"keep each object's definer instead of creating it as the user who loads it"`
	Snapshot       bool   `json:"snapshot,omitempty" yaml:"snapshot,omitempty" jsonschema:"read the source in one transaction: no row filters, one step"`
	Lock           bool   `json:"lock,omitempty" yaml:"lock,omitempty" jsonschema:"lock each table while it is read"`
	CreateDatabase bool   `json:"create_database,omitempty" yaml:"create_database,omitempty" jsonschema:"create the destination database when its server does not have it"`
	BackupFirst    bool   `json:"backup_first,omitempty" yaml:"-" jsonschema:"back up first what the destination would lose, into the backup directory"`
	Jobs           int    `json:"jobs,omitempty" yaml:"jobs,omitempty" short:"j" jsonschema:"steps to run at once; 0 chooses"`
	ChunkRows      int64  `json:"chunk_rows,omitempty" yaml:"chunk_rows,omitempty" jsonschema:"split tables larger than this many rows; 0 is 100000, -1 never"`
	OnError        string `json:"on_error,omitempty" yaml:"on_error,omitempty" jsonschema:"after a step fails: stop (the default) or continue with the steps that can still succeed"`
	DryRun         bool   `json:"dry_run,omitempty" yaml:"-" short:"n" jsonschema:"plan it and say what would be done, and do nothing"`

	// Given lists the keys the caller gave, so that one given as its zero
	// value (data_only false) wins over a profile's. A field that is not zero
	// is given whether or not it is listed.
	Given []string `json:"-" yaml:"-"`
}

// TransferResult is what a transfer did, or in a dry run would do.
type TransferResult struct {
	From string `json:"from"`
	To   string `json:"to"`
	Report
	// Recovery is the backup taken first of what the destination would lose;
	// nil without backup_first, or when there is nothing to lose.
	Recovery *Recovery `json:"recovery,omitempty"`
}

// Recovery is a transfer's backup of what its destination loses.
type Recovery struct {
	Dir  string        `json:"dir"`
	Plan []PlannedStep `json:"plan"`
	// Taken: the backup was made; false in a dry run, or when the transfer
	// stopped before it.
	Taken bool  `json:"taken"`
	Bytes int64 `json:"bytes,omitempty"`
}

// Transfer copies a database, or part of one. With backup_first, what the
// destination would lose is backed up first into a new directory in the backup
// directory.
func (o *Ops) Transfer(ctx context.Context, req TransferRequest, onEvent func(engine.Event)) (_ *TransferResult, err error) {
	defer classify(OpTransfer, &err)
	c, err := o.begin()
	if err != nil {
		return nil, err
	}
	if req.Profile != "" {
		if err := c.applyProfile(&req); err != nil {
			return nil, err
		}
	}
	lib, err := c.transferRequest(req)
	if err != nil {
		return nil, err
	}
	job, err := c.client.PrepareTransfer(ctx, lib)
	if err != nil {
		return nil, err
	}
	defer func() { _ = job.Close() }()

	result := &TransferResult{From: job.From, To: job.To, Report: newReport(req.DryRun, job.Jobs, job.Steps, job.Notices, job.Pending)}
	if job.Recovery != nil {
		result.Recovery = &Recovery{Dir: job.Recovery.Dir, Plan: planned(job.Recovery.Steps)}
	}
	if req.DryRun {
		return result, nil
	}
	run, err := job.Run(ctx, onEvent)
	if run != nil {
		result.ran(run.Steps, run.Notices, run.Bytes, run.Elapsed)
		if run.Recovery != nil {
			result.Recovery.Taken, result.Recovery.Bytes = true, run.Recovery.Bytes
		}
	}
	return result, err
}

// transferRequest settles a request into the library's: references resolved,
// defaults filled in, and the recovery backup's directory named.
func (c *call) transferRequest(req TransferRequest) (lib siphon.TransferRequest, err error) {
	if req.From == "" || req.To == "" {
		return lib, fmt.Errorf("%w: a transfer needs from and to", errInvalid)
	}
	if lib.From, err = c.resolve(req.From, Reach{req.FromSSH, req.FromPasswordEnv}); err != nil {
		return lib, fmt.Errorf("from: %w", err)
	}
	e, err := c.o.engine(lib.From.Kind)
	if err != nil {
		return lib, err
	}
	if lib.Content, err = content(req.StructureOnly, req.DataOnly, req.Append); err != nil {
		return lib, err
	}
	if lib.Read, err = readOf(req.Snapshot, req.Lock, req.ChunkRows, e.Caps()); err != nil {
		return lib, err
	}
	if lib.Selection, lib.Rows, err = c.selection(req.Selection); err != nil {
		return lib, err
	}
	if lib.ContinueOnError, err = continueOnError(req.OnError); err != nil {
		return lib, err
	}
	lib.KeepDefiner, lib.Jobs, lib.SkipBroken = req.KeepDefiner, req.Jobs, true

	if isSQLFile(req.To) {
		if req.ToSSH != "" || req.ToPasswordEnv != "" || req.CreateDatabase {
			return lib, fmt.Errorf("%w: to_ssh, to_password_env and create_database are for a database, and %s is a file", errInvalid, req.To)
		}
		lib.To = siphon.ToFile{Path: c.o.path(req.To)}
		return lib, nil
	}
	to, err := c.resolve(req.To, Reach{req.ToSSH, req.ToPasswordEnv})
	if err != nil {
		return lib, fmt.Errorf("to: %w", err)
	}
	if e.Caps().Servers && to.Database == "" && to.Kind == lib.From.Kind {
		// A server takes the source's database, by its name.
		to.Database = lib.From.Database
		if to.Database != "" && !to.Policy.AllowsDatabase(to.Database) {
			return lib, fmt.Errorf("to: %w: %s would take the source's database, %s, which is not one it may use (databases: %s)",
				siphon.ErrDatabaseNotAllowed, to.Label(), to.Database, strings.Join(to.Policy.Databases, ", "))
		}
	}
	lib.To = siphon.ToDatabase{Target: to, CreateDatabase: req.CreateDatabase}
	if req.BackupFirst && lib.Content != engine.ContentDataAppend {
		if lib.EncryptFor, err = c.encryptFor(nil, false); err != nil {
			return lib, err
		}
		lib.RecoveryDir, err = c.newBackupDir("recovery-", to)
	}
	return lib, err
}

// isSQLFile reports whether a destination names a file to write rather than a
// database.
func isSQLFile(to string) bool {
	if config.IsURL(to) {
		return false
	}
	to = strings.ToLower(to)
	return strings.HasSuffix(to, ".sql") || strings.HasSuffix(to, ".sql.gz") || strings.HasSuffix(to, ".sql.zst")
}

// content reads what of the objects moves.
func content(structureOnly, dataOnly, appendRows bool) (engine.Content, error) {
	chosen, content := 0, engine.ContentAll
	for _, option := range []struct {
		given   bool
		content engine.Content
	}{
		{structureOnly, engine.ContentStructure}, {dataOnly, engine.ContentDataReplace}, {appendRows, engine.ContentDataAppend},
	} {
		if option.given {
			chosen, content = chosen+1, option.content
		}
	}
	if chosen > 1 {
		return 0, fmt.Errorf("%w: structure_only moves no rows, data_only replaces those there are and append adds to them: choose one", errInvalid)
	}
	return content, nil
}

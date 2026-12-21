package ops

import (
	"context"
	"fmt"
	"strings"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
)

// TransferRequest copies a database, or part of one, into another of the
// same engine or into a SQL file. It is also what a transfer profile
// (transfers: in the configuration) holds: every field with a yaml key.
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
	NoBackup       bool   `json:"no_backup,omitempty" yaml:"-" jsonschema:"do not back up first what the destination would lose"`
	Jobs           int    `json:"jobs,omitempty" yaml:"jobs,omitempty" short:"j" jsonschema:"steps to run at once; 0 chooses"`
	ChunkRows      int64  `json:"chunk_rows,omitempty" yaml:"chunk_rows,omitempty" jsonschema:"split tables larger than this many rows; 0 is 100000, -1 never"`
	OnError        string `json:"on_error,omitempty" yaml:"on_error,omitempty" jsonschema:"after a step fails: stop (the default) or continue with the steps that can still succeed"`
	DryRun         bool   `json:"dry_run,omitempty" yaml:"-" short:"n" jsonschema:"plan it and say what would be done, and do nothing"`

	// Given lists the keys the caller gave, which a profile does not
	// override. Nil takes every key whose value is not the zero value as
	// given.
	Given []string `json:"-" yaml:"-"`
}

// TransferResult is what a transfer did, or in a dry run would do.
type TransferResult struct {
	From string `json:"from"`
	To   string `json:"to"`
	Report
	// Recovery is the backup taken first of what the destination would
	// lose; nil when there is nothing to lose or no_backup.
	Recovery *Recovery `json:"recovery,omitempty"`
}

// Recovery is a transfer's backup of what its destination loses.
type Recovery struct {
	Dir  string        `json:"dir"`
	Plan []PlannedStep `json:"plan"`
	// Taken: the backup was made; false in a dry run, or when the
	// transfer stopped before it.
	Taken bool  `json:"taken"`
	Bytes int64 `json:"bytes,omitempty"`
}

// IsSQLFile reports whether a destination names a file to write rather
// than a database.
func IsSQLFile(to string) bool {
	lower := strings.ToLower(to)
	for _, suffix := range []string{".sql", ".sql.gz", ".sql.zst"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// Transfer copies a database, or part of one. Without AllowWrites only a
// dry run is allowed. Unless no_backup, what the destination would lose is
// backed up first into a new directory in the backup directory.
func (o *Ops) Transfer(ctx context.Context, inv Invocation, req TransferRequest) (*TransferResult, error) {
	result, err := o.transfer(ctx, inv, req)
	return result, wrap(OpTransfer, err)
}

func (o *Ops) transfer(ctx context.Context, inv Invocation, req TransferRequest) (*TransferResult, error) {
	c, err := o.begin(inv)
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
	if !inv.AllowWrites && !req.DryRun {
		return nil, fmt.Errorf("%w: a transfer writes to its destination; give dry_run to see the plan", ErrWritesNotAllowed)
	}
	client, err := c.client()
	if err != nil {
		return nil, err
	}
	job, err := client.PrepareTransfer(ctx, lib)
	if err != nil {
		return nil, err
	}
	defer func() { _ = job.Close() }()

	result := &TransferResult{From: job.From, To: job.To, Report: Report{
		DryRun: req.DryRun, Jobs: job.Jobs, Plan: planned(job.Steps), Notices: notices(job.Notices),
		Pending: actions(job.Pending), Steps: []StepResult{},
	}}
	if job.Recovery != nil {
		result.Recovery = &Recovery{Dir: job.Recovery.Dir, Plan: planned(job.Recovery.Steps)}
	}
	if req.DryRun {
		return result, nil
	}
	run, runErr := job.Run(ctx, inv.OnEvent)
	if run != nil {
		result.Steps, result.Bytes, result.Elapsed = outcomes(run.Steps), run.Bytes, Duration(run.Elapsed)
		result.Notices = notices(run.Notices)
		if run.Recovery != nil && result.Recovery != nil {
			result.Recovery.Taken, result.Recovery.Bytes = true, run.Recovery.Bytes
		}
	}
	return result, runErr
}

// transferRequest settles a request into the library's: references
// resolved, defaults filled in, and the recovery backup's directory named.
func (c *call) transferRequest(req TransferRequest) (siphon.TransferRequest, error) {
	var lib siphon.TransferRequest
	if req.From == "" || req.To == "" {
		return lib, fmt.Errorf("%w: a transfer needs from and to", errInvalid)
	}
	from, err := c.resolve(req.From, req.FromSSH, req.FromPasswordEnv)
	if err != nil {
		return lib, fmt.Errorf("from: %w", err)
	}
	e, err := c.o.engine(from.Kind)
	if err != nil {
		return lib, err
	}
	caps := e.Caps()
	lib.From = from

	if lib.Content, err = content(req.StructureOnly, req.DataOnly, req.Append); err != nil {
		return lib, err
	}
	var to engine.Target
	if IsSQLFile(req.To) && !strings.Contains(req.To, "://") {
		if req.ToSSH != "" || req.ToPasswordEnv != "" {
			return lib, fmt.Errorf("%w: to_ssh and to_password_env do not apply to a file", errInvalid)
		}
		home, _ := c.o.rt.GetHome()
		lib.To = siphon.ToFile{Path: expandHome(req.To, home)}
		if req.CreateDatabase {
			return lib, fmt.Errorf("%w: create_database: a file is written whole", errInvalid)
		}
	} else {
		if to, err = c.resolve(req.To, req.ToSSH, req.ToPasswordEnv); err != nil {
			return lib, fmt.Errorf("to: %w", err)
		}
		if caps.Servers && to.Database == "" && to.Kind == from.Kind {
			// A server takes the source's database, by its name.
			to.Database = from.Database
			if to.Database != "" && !to.Policy.AllowsDatabase(to.Database) {
				return lib, fmt.Errorf("to: %w: %s would take the source's database, %s, which is not one it may use (databases: %s)",
					siphon.ErrDatabaseNotAllowed, to.Label(), to.Database, strings.Join(to.Policy.Databases, ", "))
			}
		}
		lib.To = siphon.ToDatabase{Target: to, CreateDatabase: req.CreateDatabase}
	}

	if lib.Read, err = readOf(req.Snapshot, req.Lock, req.ChunkRows, caps); err != nil {
		return lib, err
	}
	if lib.Selection, lib.Rows, err = c.selection(req.Selection); err != nil {
		return lib, err
	}
	if lib.ContinueOnError, err = continueOnError(req.OnError); err != nil {
		return lib, err
	}
	lib.KeepDefiner, lib.Jobs = req.KeepDefiner, req.Jobs

	if _, toDatabase := lib.To.(siphon.ToDatabase); toDatabase && !req.NoBackup && lib.Content != engine.ContentDataAppend {
		if lib.RecoveryDir, err = c.newBackupDir("recovery-", to); err != nil {
			return lib, err
		}
	}
	return lib, nil
}

// content reads what of the objects moves.
func content(structureOnly, dataOnly, appendRows bool) (engine.Content, error) {
	switch {
	case structureOnly && (dataOnly || appendRows):
		return 0, fmt.Errorf("%w: structure_only moves no rows, and data_only and append move only rows", errInvalid)
	case structureOnly:
		return engine.ContentStructure, nil
	case appendRows:
		return engine.ContentDataAppend, nil
	case dataOnly:
		return engine.ContentDataReplace, nil
	}
	return engine.ContentAll, nil
}

func expandHome(path, home string) string {
	if home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return home + path[1:]
	}
	return path
}

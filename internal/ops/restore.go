package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
)

// RestoreRequest loads a backup into a database.
type RestoreRequest struct {
	From string `json:"from" jsonschema:"the backup: its name in the backup directory, or its directory (a path with a /)"`
	To   string `json:"to" jsonschema:"the database to restore into: NAME, NAME:DATABASE or a URL; a server takes the backup's database"`
	Reach

	Tables  []string `json:"tables,omitempty" flag:"table" short:"t" jsonschema:"restore only these tables: names, globs or /regular expressions/"`
	Exclude []string `json:"exclude,omitempty" jsonschema:"tables to leave out, in the same forms"`
	Include []string `json:"include,omitempty" jsonschema:"also restore these when tables are named: views, routines, events, triggers"`
	Skip    []string `json:"skip,omitempty" jsonschema:"leave these out: views, routines, events, triggers"`
	Only    []string `json:"only,omitempty" jsonschema:"restore just these and no tables: views, routines, events, triggers"`

	Force          bool `json:"force,omitempty" jsonschema:"restore into a database that is not empty; what the backup holds replaces what is there of the same name"`
	CreateDatabase bool `json:"create_database,omitempty" jsonschema:"create the database when its server does not have it"`
	Jobs           int  `json:"jobs,omitempty" short:"j" jsonschema:"steps to load at once; 0 chooses"`
	Unlock
	OnError string `json:"on_error,omitempty" jsonschema:"after a step fails: stop (the default) or continue"`
	DryRun  bool   `json:"dry_run,omitempty" short:"n" jsonschema:"verify the backup, plan it and say what would be done, and do nothing"`
}

// RestoreResult is what a restore did, or in a dry run would do.
type RestoreResult struct {
	// From is the backup's directory.
	From   string         `json:"from"`
	To     string         `json:"to"`
	Backup *BackupSummary `json:"backup"`
	Report
}

// Restore loads a backup, or part of one, into a database. Every file of the
// backup is checked before anything connects.
func (o *Ops) Restore(ctx context.Context, req RestoreRequest, onEvent func(engine.Event)) (_ *RestoreResult, err error) {
	defer classify(OpRestore, &err)
	c, err := o.beginReading(req.Unlock)
	if err != nil {
		return nil, err
	}
	lib, err := c.restoreRequest(req)
	if err != nil {
		return nil, err
	}
	job, err := c.client.PrepareRestore(ctx, lib)
	if errors.Is(err, siphon.ErrNotEmpty) {
		return nil, fmt.Errorf("%w (--force)", err)
	}
	if err != nil {
		return nil, withKeyHint(err)
	}
	defer func() { _ = job.Close() }()
	result := &RestoreResult{
		From: job.From, To: job.To, Backup: summary(job.From, job.Manifest),
		Report: newReport(req.DryRun, job.Jobs, job.Steps, job.Notices, job.Pending),
	}
	if req.DryRun {
		return result, nil
	}
	run, err := job.Run(ctx, onEvent)
	if run != nil {
		result.ran(run.Steps, run.Notices, run.Bytes, run.Elapsed)
	}
	return result, err
}

func (c *call) restoreRequest(req RestoreRequest) (lib siphon.RestoreRequest, err error) {
	if req.From == "" || req.To == "" {
		return lib, fmt.Errorf("%w: a restore needs from and to", errInvalid)
	}
	if lib.Dir, err = c.backupDir(req.From); err != nil {
		return lib, fmt.Errorf("from: %w", err)
	}
	if lib.To, err = c.resolve(req.To, req.Reach); err != nil {
		return lib, fmt.Errorf("to: %w", err)
	}
	if lib.Selection, err = objects(req.Tables, req.Exclude, req.Include, req.Skip, req.Only); err != nil {
		return lib, err
	}
	lib.Force, lib.CreateDatabase, lib.Jobs = req.Force, req.CreateDatabase, req.Jobs
	lib.ContinueOnError, err = continueOnError(req.OnError)
	return lib, err
}

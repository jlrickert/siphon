package siphon

import (
	"errors"

	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/job"
	"github.com/jlrickert/siphon/internal/proc"
)

// The errors operations return wrap one of these, inside an *OpError.
var (
	// ErrUnknownEngine: the client was given no engine of a target's kind.
	ErrUnknownEngine = errors.New("no such engine")
	// ErrInvalidRequest: a request says something impossible, such as row
	// filters on a move of definitions only. It is refused before anything
	// connects.
	ErrInvalidRequest = errors.New("invalid request")
	// ErrNoDatabase: an operation that works in a database was given a
	// server without one, or no file.
	ErrNoDatabase = errors.New("no database named")
	// ErrNoSuchDatabase: a database does not exist, and was not asked to be
	// created.
	ErrNoSuchDatabase = engine.ErrNoSuchDatabase
	// ErrDatabaseExists: a database to create is there already.
	ErrDatabaseExists = errors.New("database exists already")
	// ErrDatabaseNotAllowed: a target names a database its policy does not
	// let it use.
	ErrDatabaseNotAllowed = errors.New("database not allowed")
	// ErrReadOnly: something would be written to a target that is
	// read-only, or a read-only query was given a statement that writes, or
	// that its engine cannot tell does not.
	ErrReadOnly = engine.ErrReadOnly
	// ErrSameDatabase: the source and the destination of a move are one
	// database.
	ErrSameDatabase = errors.New("the source and the destination are the same database")
	// ErrDestinationChanged: what the destination holds changed after the
	// move was prepared, so what was found then, and shown, no longer holds.
	// Nothing was written.
	ErrDestinationChanged = errors.New("the destination changed after the move was prepared")
	// ErrPartLeftOut: a table would be replaced at the destination while a
	// partition or child it has there is not in the move, and would be lost
	// with it. The message names both, which the caller may not have.
	ErrPartLeftOut = errors.New("part of a table that is replaced is left out")
	// ErrNoSuchObject: a selection names a table or view the source does
	// not have, or a move of rows a table the destination does not have.
	ErrNoSuchObject = errors.New("no such object")
	// ErrCodeHidden: the user of a database may see that there are routines,
	// and not read their code, so they cannot be moved. The message names them
	// and says what to grant.
	ErrCodeHidden = engine.ErrCodeHidden
	// ErrWouldRefuse: the destination's server would refuse part of a move
	// until something there is changed, which the message says. Nothing was
	// written.
	ErrWouldRefuse = errors.New("the destination would refuse part of the move")
	// ErrTransferFailed: a transfer ran and steps of it failed. The error
	// also wraps a *Failure that names them.
	ErrTransferFailed = errors.New("transfer failed")
	// ErrJobUsed: a job was run twice, or after it was closed.
	ErrJobUsed = errors.New("the job has already run or been closed")
	// ErrBackupFailed: a backup did not finish. Nothing of it is left
	// behind. When steps of it failed, the error also wraps a *Failure.
	ErrBackupFailed = errors.New("backup failed")
	// ErrBackupExists: a backup, or a transfer's recovery backup, was given
	// a directory that is there already. A backup is written only into a
	// new one.
	ErrBackupExists = errors.New("the backup directory already exists")
	// ErrRestoreFailed: a restore ran and steps of it failed. The error also
	// wraps a *Failure that names them.
	ErrRestoreFailed = errors.New("restore failed")
	// ErrNotEmpty: a restore would load into a database that holds
	// something, and was not forced to.
	ErrNotEmpty = errors.New("the destination is not empty")
	// ErrRestoreWhole: a restore of part of a backup that can only be
	// restored whole, as one unit of it belongs to all it holds.
	ErrRestoreWhole = errors.New("the backup can only be restored whole")
	// ErrNotBackup: a directory holds no finished backup.
	ErrNotBackup = archive.ErrNotBackup
	// ErrCorrupt: a backup's files do not match its manifest.
	ErrCorrupt = archive.ErrCorrupt
	// ErrNeedsKey: a backup is encrypted, and the client has no private key.
	ErrNeedsKey = archive.ErrNeedsKey
	// ErrWrongKey: a backup is encrypted for other keys than the client has.
	ErrWrongKey = archive.ErrWrongKey
	// ErrToolNotFound: a client program is not installed.
	ErrToolNotFound = proc.ErrToolNotFound
)

// OpError is the error of an operation: which, on what, and why.
type OpError struct {
	// Op is the operation: ping, inspect, query, execute, create, drop, transfer,
	// backup, restore, verify, list, extract.
	Op string
	// Target names what it failed on, as Target.Label does, or the backup
	// directory of verify, list and extract; empty when the failure is not
	// about one target.
	Target string
	Err    error
}

func (e *OpError) Error() string {
	if e.Target == "" {
		return e.Op + ": " + e.Err.Error()
	}
	return e.Op + " " + e.Target + ": " + e.Err.Error()
}

func (e *OpError) Unwrap() error { return e.Err }

func opError(op string, t engine.Target, err error) error {
	if err == nil {
		return nil
	}
	var already *OpError
	if errors.As(err, &already) {
		return err
	}
	return &OpError{Op: op, Target: t.Label(), Err: err}
}

// Failure names the steps of a run that failed. StepError is one of them,
// and StepOutcome what happened to a step.
type (
	Failure     = job.Failure
	StepError   = job.StepError
	StepOutcome = job.Outcome
	// ToolError is the failure of a client program, with the end of what
	// it wrote to its error output.
	ToolError = proc.ToolError
)

// Why a step was skipped: the Err of a skipped step's outcome.
var (
	ErrEarlierStepFailed = job.ErrEarlierFailed
	ErrDependsOnFailed   = job.ErrDependsOnFailed
	ErrInterrupted       = job.ErrInterrupted
)

package engine

import "time"

// Event is what running a plan reports about a step.
type Event struct {
	Kind EventKind
	// Recovery: the step is one of the backup a transfer takes first of what
	// its destination would lose, and Step, Finished and Total are about
	// that backup's plan.
	Recovery bool
	// Step is the step's index in its plan.
	Step   int
	Phase  Phase
	Covers Coverage
	Chunk  int
	// Bytes is what the step has moved: so far for EventProgress, in all
	// for EventFinished.
	Bytes   int64
	Elapsed time.Duration
	// Status and Err are set on EventFinished.
	Status Status
	Err    error
	// Finished and Total count the plan's steps.
	Finished, Total int
}

// EventKind says what an Event reports.
type EventKind string

const (
	// EventStarted: the step began.
	EventStarted EventKind = "started"
	// EventProgress: the step is running; Bytes is what it moved so far.
	// Sent about twice a second.
	EventProgress EventKind = "progress"
	// EventFinished: the step ended, as Status says.
	EventFinished EventKind = "finished"
)

// Status is how a step ended.
type Status string

const (
	StatusDone   Status = "done"
	StatusFailed Status = "failed"
	// StatusSkipped: the step did not run, because an earlier step it
	// depends on failed or the run was stopped.
	StatusSkipped Status = "skipped"
)

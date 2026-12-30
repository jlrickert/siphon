package job

import (
	"errors"
	"fmt"
	"time"

	"github.com/jlrickert/siphon/engine"
)

// Why a step was skipped. They are the Err of a skipped step's Outcome.
var (
	// ErrEarlierFailed: the run stopped at an earlier failure.
	ErrEarlierFailed = errors.New("an earlier step failed")
	// ErrDependsOnFailed: an earlier step covering the same table, or the
	// whole selection, failed, so this one would build on something that did
	// not happen.
	ErrDependsOnFailed = errors.New("a step it builds on failed")
	// ErrInterrupted: the step was stopped part way, by another step's
	// failure or by the caller, or the caller stopped the run before it.
	ErrInterrupted = errors.New("interrupted")
)

// Outcome is what happened to one step.
type Outcome struct {
	// Step is the step's index in its plan.
	Step   int
	Phase  engine.Phase
	Covers engine.Coverage
	Chunk  int
	Status engine.Status
	// Bytes is what the step moved.
	Bytes   int64
	Elapsed time.Duration
	// Err is why the step failed or was skipped.
	Err error
}

// Result is what a run did.
type Result struct {
	// Steps are the outcomes of the plan's steps, in plan order.
	Steps []Outcome
	// Bytes is what every step moved together.
	Bytes   int64
	Elapsed time.Duration
}

// Failed returns the outcomes of the steps that failed.
func (r *Result) Failed() []Outcome {
	var failed []Outcome
	for _, o := range r.Steps {
		if o.Status == engine.StatusFailed {
			failed = append(failed, o)
		}
	}
	return failed
}

// Err returns nil when no step failed, and otherwise a *Failure naming the
// steps that did.
func (r *Result) Err() error {
	failed := r.Failed()
	if len(failed) == 0 {
		return nil
	}
	f := &Failure{Total: len(r.Steps)}
	for _, o := range failed {
		f.Steps = append(f.Steps, &StepError{Step: o.Step, Phase: o.Phase, Covers: o.Covers, Chunk: o.Chunk, Err: o.Err})
	}
	return f
}

// StepError is the failure of one step.
type StepError struct {
	Step   int
	Phase  engine.Phase
	Covers engine.Coverage
	Chunk  int
	Err    error
}

func (e *StepError) Error() string {
	return StepName(e.Phase, e.Covers, e.Chunk) + ": " + e.Err.Error()
}

func (e *StepError) Unwrap() error { return e.Err }

// Failure is the failure of some steps of a run.
type Failure struct {
	// Steps are the failed steps, in plan order.
	Steps []*StepError
	// Total is how many steps the plan has.
	Total int
}

func (f *Failure) Error() string {
	return fmt.Sprintf("%d of %d steps failed; first: %v", len(f.Steps), f.Total, f.Steps[0])
}

// Unwrap returns the failures of the steps, for errors.Is and errors.As.
func (f *Failure) Unwrap() []error {
	errs := make([]error, len(f.Steps))
	for i, step := range f.Steps {
		errs[i] = step
	}
	return errs
}

// StepName names a step in messages: its phase, what it covers when that
// is one table, and its chunk when it is one of several.
func StepName(phase engine.Phase, covers engine.Coverage, chunk int) string {
	name := string(phase)
	if !covers.Table.IsZero() {
		name += " " + covers.Table.String()
	}
	if chunk > 0 {
		name += fmt.Sprintf("#%d", chunk)
	}
	return name
}

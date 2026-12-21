// Package job runs a plan: each step's stream from a Source into a Sink, in
// order, with the steps that may run side by side doing so, and reports
// what happens as events.
//
// What a step's stream is read from and written to is the whole difference
// between a transfer (a dump into a load, or into one file), a backup (a
// dump into a file of its own) and a restore (a file into a load), so the
// same run serves all of them.
package job

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/pool"
	"github.com/jlrickert/siphon/internal/scope"
	"github.com/jlrickert/siphon/proc"
)

// ReportInterval is how often a running step reports the bytes it has moved.
const ReportInterval = 500 * time.Millisecond

// cleanupTimeout bounds sending a step's Cleanup after it did not finish.
const cleanupTimeout = time.Minute

// AutoJobs caps the parallelism chosen when the caller names none. Every
// job holds a connection, and through an SSH host each is a channel the
// host may limit.
const AutoJobs = 4

// Jobs settles how many steps run at once: requested, or when that is zero
// a number that suits the machine.
func Jobs(requested int) int {
	if requested > 0 {
		return requested
	}
	return max(1, min(AutoJobs, runtime.GOMAXPROCS(0)))
}

// Why a step was skipped. They are the Err of a skipped step's Outcome.
var (
	// ErrEarlierFailed: the run stopped at an earlier failure.
	ErrEarlierFailed = errors.New("an earlier step failed")
	// ErrDependsOnFailed: an earlier step covering the same table failed,
	// so this one would build on something that did not happen.
	ErrDependsOnFailed = errors.New("an earlier step for the same table failed")
	// ErrInterrupted: the step was stopped part way, by another step's
	// failure or by the caller.
	ErrInterrupted = errors.New("interrupted")
)

// Unit is one step of a plan as it is about to run.
type Unit struct {
	// Index is the step's index in its plan.
	Index int
	Step  engine.Step
	// Files are the plan's private files, as written for this run.
	Files proc.Files
}

// Input is what a step's stream is read from: a program's standard output,
// or a reader. With neither the stream is only the step's Prologue.
type Input struct {
	Command *proc.Command
	Reader  io.Reader
	// Rewrite changes the stream on its way; the prologue is not rewritten.
	Rewrite engine.Rewrite
	// Done, when set, is called once the stream has ended, with the error
	// it ended with. An error it returns fails the step.
	Done func(err error) error
}

// Output is where a step's stream goes: a program's standard input, or a
// writer.
type Output struct {
	Command *proc.Command
	Writer  io.Writer
	// Done is as Input.Done.
	Done func(err error) error
}

// Source gives each step the stream it reads.
type Source interface {
	Input(ctx context.Context, u Unit) (Input, error)
}

// Sink gives each step the place its stream goes.
type Sink interface {
	Output(ctx context.Context, u Unit) (Output, error)
}

// SourceFunc is a Source as a function.
type SourceFunc func(ctx context.Context, u Unit) (Input, error)

// Input calls f.
func (f SourceFunc) Input(ctx context.Context, u Unit) (Input, error) { return f(ctx, u) }

// SinkFunc is a Sink as a function.
type SinkFunc func(ctx context.Context, u Unit) (Output, error)

// Output calls f.
func (f SinkFunc) Output(ctx context.Context, u Unit) (Output, error) { return f(ctx, u) }

// Options is a plan to run and where its streams come from and go.
type Options struct {
	Steps []engine.Step
	// Files are the plan's private files, by name. They are written 0600 in
	// a new 0700 directory just before the first step runs and removed
	// after the last.
	Files map[string]string

	Source Source
	Sink   Sink

	// Jobs is how many steps of a parallel group run at once. Less than one
	// is one.
	Jobs int
	// ContinueOnError carries on with the steps that can still succeed
	// after one fails: only later steps covering the same table are
	// skipped. Without it the first failure stops the run.
	ContinueOnError bool
	// ReduceError shortens a program's error output before it is reported
	// (engine.Planner.ReduceError). Nil keeps it as it is.
	ReduceError func(stderr string) string
	// OnEvent, when set, is told as each step starts and finishes, and
	// about every ReportInterval while it runs. Calls are made one at a
	// time.
	OnEvent func(engine.Event)
}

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
	if covers.Table != "" {
		name += " " + covers.Table
	}
	if chunk > 0 {
		name += fmt.Sprintf("#%d", chunk)
	}
	return name
}

// Run carries out a plan. What befalls its steps is in the result; the
// error is for what stopped the run as a whole: its files could not be
// written, or ctx was done.
func Run(ctx context.Context, rt *toolkit.Runtime, opts Options) (*Result, error) {
	if opts.Source == nil || opts.Sink == nil {
		return nil, errors.New("job: a run needs a source and a sink")
	}
	r := &run{rt: rt, opts: opts, result: &Result{Steps: make([]Outcome, len(opts.Steps))}, failed: map[string]bool{}}
	for i, step := range opts.Steps {
		r.result.Steps[i] = Outcome{Step: i, Phase: step.Phase, Covers: step.Covers, Chunk: step.Chunk}
	}
	start := rt.Clock().Now()
	files, cleanup, err := writeFiles(rt, opts.Files)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	r.files = files

	stopped := false
	for _, group := range groups(opts.Steps) {
		if stopped || ctx.Err() != nil {
			for _, i := range group {
				r.finish(i, engine.StatusSkipped, 0, 0, ErrEarlierFailed)
			}
			continue
		}
		// Tables that failed before this group are known before it starts;
		// decide now, so the answer does not depend on timing.
		runnable := make([]int, 0, len(group))
		for _, i := range group {
			if table := opts.Steps[i].Covers.Table; table != "" && r.failed[table] {
				r.finish(i, engine.StatusSkipped, 0, 0, ErrDependsOnFailed)
				continue
			}
			runnable = append(runnable, i)
		}
		// Largest first, so the longest step is not the last to start.
		slices.SortStableFunc(runnable, func(a, b int) int {
			ea, eb := opts.Steps[a].Estimate, opts.Steps[b].Estimate
			switch {
			case ea > eb:
				return -1
			case ea < eb:
				return 1
			}
			return 0
		})
		pool.Run(ctx, max(opts.Jobs, 1), runnable, !opts.ContinueOnError, r.runStep,
			func(i int) { r.finish(i, engine.StatusSkipped, 0, 0, ErrEarlierFailed) })

		for _, i := range runnable {
			if r.result.Steps[i].Status == engine.StatusFailed {
				if table := opts.Steps[i].Covers.Table; table != "" {
					r.failed[table] = true
				}
				stopped = !opts.ContinueOnError
			}
		}
	}
	r.result.Elapsed = rt.Clock().Now().Sub(start)
	return r.result, ctx.Err()
}

// groups splits steps into what runs together: a run of consecutive steps
// of one phase each marked Parallel, or a single step.
func groups(steps []engine.Step) [][]int {
	var out [][]int
	for i := 0; i < len(steps); {
		j := i + 1
		if steps[i].Parallel {
			for j < len(steps) && steps[j].Parallel && steps[j].Phase == steps[i].Phase {
				j++
			}
		}
		group := make([]int, 0, j-i)
		for k := i; k < j; k++ {
			group = append(group, k)
		}
		out = append(out, group)
		i = j
	}
	return out
}

type run struct {
	rt     *toolkit.Runtime
	opts   Options
	result *Result
	files  proc.Files

	mu       sync.Mutex
	finished int
	// failed holds the tables whose steps failed, so later steps skip the
	// same table instead of building on a step that did not happen.
	failed map[string]bool
}

func (r *run) runStep(ctx context.Context, i int) error {
	step := r.opts.Steps[i]
	r.emit(i, engine.Event{Kind: engine.EventStarted}, false)
	start := r.rt.Clock().Now()
	unit := Unit{Index: i, Step: step, Files: r.files}

	var written int64
	var output Output
	err := func() error {
		input, err := r.opts.Source.Input(ctx, unit)
		if err != nil {
			return err
		}
		output, err = r.opts.Sink.Output(ctx, unit)
		if err != nil {
			if input.Done != nil {
				_ = input.Done(err)
			}
			return err
		}
		pipe := proc.Pipe{
			Source: input.Command, In: input.Reader, Rewrite: input.Rewrite, Prologue: step.Prologue,
			Sink: output.Command, Out: output.Writer,
		}
		stop := r.reportBytes(i, &pipe)
		written, err = proc.Run(ctx, r.rt, pipe)
		stop()
		if input.Done != nil {
			if doneErr := input.Done(err); err == nil {
				err = doneErr
			}
		}
		if output.Done != nil {
			if doneErr := output.Done(err); err == nil {
				err = doneErr
			}
		}
		return err
	}()
	if err != nil {
		err = r.cleanup(ctx, step, output, err)
	}
	elapsed := r.rt.Clock().Now().Sub(start)
	if err != nil && ctx.Err() != nil {
		// The run was stopped under this step, by another step's failure or
		// by the caller. Its own error would only be the sound of that, and
		// would bury the failure that matters.
		r.finish(i, engine.StatusSkipped, written, elapsed, ErrInterrupted)
		return err
	}
	if err != nil {
		var toolErr *proc.ToolError
		if errors.As(err, &toolErr) && r.opts.ReduceError != nil {
			toolErr.Stderr = r.opts.ReduceError(toolErr.Stderr)
		}
		r.finish(i, engine.StatusFailed, written, elapsed, err)
		return err
	}
	r.finish(i, engine.StatusDone, written, elapsed, nil)
	return nil
}

// cleanup sends a step's Cleanup to the program it was loading into, when
// the step did not finish. It runs although ctx may be done: an interrupted
// load leaves the same things behind as a failed one.
func (r *run) cleanup(ctx context.Context, step engine.Step, output Output, cause error) error {
	if step.Cleanup == "" || output.Command == nil {
		return cause
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if _, err := proc.Run(ctx, r.rt, proc.Pipe{Prologue: step.Cleanup, Sink: output.Command}); err != nil {
		return fmt.Errorf("%w (and cleaning up after it: %v)", cause, err)
	}
	return cause
}

// reportBytes has the pipe count what it moves, and reports it as a
// progress event every ReportInterval until the returned function is
// called.
func (r *run) reportBytes(i int, pipe *proc.Pipe) (stop func()) {
	if r.opts.OnEvent == nil {
		return func() {}
	}
	pipe.Progress = new(atomic.Int64)
	ticker := r.rt.SchedulingClock().NewTicker(ReportInterval)
	done := make(chan struct{})
	stopped := make(chan struct{})
	start := r.rt.Clock().Now()
	go func() {
		defer close(stopped)
		for {
			select {
			case <-ticker.C():
				r.emit(i, engine.Event{
					Kind: engine.EventProgress, Bytes: pipe.Progress.Load(), Elapsed: r.rt.Clock().Now().Sub(start),
				}, false)
			case <-done:
				return
			}
		}
	}()
	return func() {
		ticker.Stop()
		close(done)
		<-stopped
	}
}

func (r *run) finish(i int, status engine.Status, bytes int64, elapsed time.Duration, err error) {
	r.mu.Lock()
	o := &r.result.Steps[i]
	o.Status, o.Bytes, o.Elapsed, o.Err = status, bytes, elapsed, err
	r.result.Bytes += bytes
	r.mu.Unlock()
	r.emit(i, engine.Event{Kind: engine.EventFinished, Bytes: bytes, Elapsed: elapsed, Status: status, Err: err}, true)
}

// emit tells the caller about step i, one call at a time.
func (r *run) emit(i int, e engine.Event, final bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if final {
		r.finished++
	}
	if r.opts.OnEvent == nil {
		return
	}
	step := r.opts.Steps[i]
	e.Step, e.Phase, e.Covers, e.Chunk = i, step.Phase, step.Covers, step.Chunk
	e.Finished, e.Total = r.finished, len(r.opts.Steps)
	r.opts.OnEvent(e)
}

// writeFiles puts a plan's private files in a new directory only the
// current user can enter, and returns their host paths by name and the
// function that removes them.
func writeFiles(rt *toolkit.Runtime, files map[string]string) (proc.Files, func(), error) {
	if len(files) == 0 {
		return nil, func() {}, nil
	}
	dir, err := scope.MakePrivateDir(rt)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = rt.Remove(dir, true) }
	paths := proc.Files{}
	for name, content := range files {
		if name == "" || filepath.Base(name) != name {
			cleanup()
			return nil, nil, fmt.Errorf("plan file %q: a plan file is named by a plain file name", name)
		}
		file := filepath.Join(dir, name)
		if err := rt.WriteFile(file, []byte(content), 0o600); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("writing %s: %w", name, err)
		}
		if err := rt.Chmod(file, 0o600); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("writing %s: %w", name, err)
		}
		// The client programs open the file themselves, so they need its
		// path on the host.
		host, err := rt.HostPath(file)
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		paths[name] = host
	}
	return paths, cleanup, nil
}

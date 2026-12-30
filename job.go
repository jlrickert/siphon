package siphon

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/job"
	"github.com/jlrickert/siphon/internal/scope"
)

// prepared is what every prepared job is: something that runs once, over
// connections that Close lets go of.
type prepared struct {
	sc *scope.Scope

	mu   sync.Mutex
	used bool
}

// start marks the job run. One that ran before, or was closed, is
// ErrJobUsed.
func (p *prepared) start(op, target string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.used {
		return &OpError{Op: op, Target: target, Err: ErrJobUsed}
	}
	p.used = true
	return nil
}

// Close lets go of the job's connections, whether or not it ran. A job that
// is closed cannot run.
func (p *prepared) Close() error {
	p.mu.Lock()
	p.used = true
	p.mu.Unlock()
	return p.sc.Close()
}

// jobCount settles how many steps run at once: what was asked for, or one
// where the engine has one writer or the read is one step.
func jobCount(requested int, caps engine.Caps, read engine.Read) int {
	if _, snapshot := read.(engine.Snapshot); snapshot || !caps.ParallelData {
		return 1
	}
	return job.Jobs(requested)
}

// runSteps runs a plan. When steps of it failed the error wraps failed and
// a *Failure.
func (c *Client) runSteps(ctx context.Context, opts job.Options, failed error) (*job.Result, error) {
	result, err := job.Run(ctx, c.rt, opts)
	if result == nil {
		return &job.Result{}, err
	}
	if failure := result.Err(); err == nil && failure != nil {
		err = fmt.Errorf("%w: %w", failed, failure)
	}
	return result, err
}

// cloneSteps copies steps for a caller to look at, or change, without
// changing what runs.
func cloneSteps(steps []engine.Step) []engine.Step {
	steps = slices.Clone(steps)
	for i := range steps {
		dump := &steps[i].Dump
		dump.Args, dump.Env, dump.Aliases = slices.Clone(dump.Args), slices.Clone(dump.Env), slices.Clone(dump.Aliases)
	}
	return steps
}

// addNotices appends the notices not given yet: both ends of a move may
// miss the same program.
func addNotices(notices []engine.Notice, more ...engine.Notice) []engine.Notice {
	for _, n := range more {
		if !slices.Contains(notices, n) {
			notices = append(notices, n)
		}
	}
	return notices
}

// mergeFiles puts the private files of a dump and a load together.
func mergeFiles(sets ...map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for _, set := range sets {
		for name, content := range set {
			if existing, ok := out[name]; ok && existing != content {
				return nil, fmt.Errorf("two plan files are called %s", name)
			}
			out[name] = content
		}
	}
	return out, nil
}

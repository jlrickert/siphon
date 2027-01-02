package job

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/clock"
	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/proc"
	"github.com/stretchr/testify/require"
)

// shPaths runs both programs of a test plan with the shell.
var shPaths = map[string]string{"dump": "/bin/sh", "load": "/bin/sh"}

func table(name string) engine.Coverage {
	return engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: name}}
}

// shStep is a step whose dump is a shell script; its load is the script
// given to runPlan.
func shStep(phase engine.Phase, covers engine.Coverage, dump string) engine.Step {
	step := engine.Step{Phase: phase, Covers: covers}
	if dump != "" {
		step.Dump = engine.ToolCall{Tool: "dump", Args: []string{"-c", dump}}
	}
	return step
}

// loader is a sink that runs a shell script per step, chosen by the step.
func loader(load func(engine.Step) string) Sink {
	return sinkFunc(func(ctx context.Context, u Unit) (Output, error) {
		return Load{Call: engine.ToolCall{Tool: "load", Args: []string{"-c", load(u.Step)}}, Path: "/bin/sh"}.Output(ctx, u)
	})
}

type sinkFunc func(ctx context.Context, u Unit) (Output, error)

func (f sinkFunc) Output(ctx context.Context, u Unit) (Output, error) { return f(ctx, u) }

func reduce(stderr string) string { return "tool said: " + stderr }

// runPlan runs steps with /bin/sh as both programs, the way a transfer into
// a database wires it.
func runPlan(t *testing.T, opts Options, load func(engine.Step) string) (*Result, []engine.Event, error) {
	t.Helper()
	sb := sandbox.NewSandbox(t, nil)
	var mu sync.Mutex
	var events []engine.Event
	opts.Source = Dumps{Paths: shPaths}
	opts.Sink = loader(load)
	opts.ReduceError = reduce
	opts.OnEvent = func(e engine.Event) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	result, err := Run(context.Background(), sb.Runtime(), opts)
	return result, events, err
}

func discard(engine.Step) string { return "cat >/dev/null" }

func statuses(result *Result) map[string]engine.Status {
	out := map[string]engine.Status{}
	for _, o := range result.Steps {
		out[engine.StepName(o.Phase, o.Covers, o.Chunk)] = o.Status
	}
	return out
}

func TestRun_StopsAtTheFirstFailure(t *testing.T) {
	t.Parallel()
	steps := []engine.Step{
		shStep("schema", table("a"), "echo a"),
		shStep("schema", table("b"), "echo b"),
		shStep("schema", table("c"), "echo c"),
		shStep("data", table("a"), "echo a"),
	}
	result, events, err := runPlan(t, Options{Steps: steps, Jobs: 4}, func(s engine.Step) string {
		if s.Covers.Table.Name == "b" {
			return "cat >/dev/null; echo 'no such table' >&2; exit 1"
		}
		return "cat >/dev/null"
	})
	require.NoError(t, err)
	require.Equal(t, map[string]engine.Status{
		"schema a": engine.StatusDone, "schema b": engine.StatusFailed, "schema c": engine.StatusSkipped, "data a": engine.StatusSkipped,
	}, statuses(result))
	// The engine's reading of the tool's message, not the raw text.
	require.EqualError(t, result.Steps[1].Err, "sh: exit status 1: tool said: no such table")
	require.ErrorIs(t, result.Steps[2].Err, ErrEarlierFailed)

	last := events[len(events)-1]
	require.Equal(t, engine.EventFinished, last.Kind)
	require.Equal(t, 4, last.Finished)
	require.Equal(t, 4, last.Total)
	// A skipped step only finishes; one that ran starts first.
	kinds := map[int][]engine.EventKind{}
	for _, e := range events {
		kinds[e.Step] = append(kinds[e.Step], e.Kind)
	}
	require.Equal(t, []engine.EventKind{engine.EventStarted, engine.EventFinished}, kinds[0])
	require.Equal(t, []engine.EventKind{engine.EventFinished}, kinds[3])
}

func TestRun_ContinueSkipsWhatDependsOnAFailure(t *testing.T) {
	t.Parallel()
	steps := []engine.Step{
		shStep("schema", table("a"), "echo a"),
		shStep("schema", table("b"), "exit 2"),
		shStep("schema", table("c"), "echo c"),
		shStep("data", table("a"), "echo a"),
		shStep("data", table("b"), "echo b"),
		shStep("data", table("c"), "echo c"),
		shStep("views", engine.Coverage{Kind: engine.CoverViews}, "echo v"),
	}
	for i := 3; i <= 5; i++ {
		steps[i].Parallel = true
	}
	result, _, err := runPlan(t, Options{Steps: steps, Jobs: 2, ContinueOnError: true}, discard)
	require.NoError(t, err)
	require.Equal(t, map[string]engine.Status{
		"schema a": engine.StatusDone, "schema b": engine.StatusFailed, "schema c": engine.StatusDone,
		"data a": engine.StatusDone, "data b": engine.StatusSkipped, "data c": engine.StatusDone,
		"views": engine.StatusDone,
	}, statuses(result))
	require.ErrorIs(t, result.Steps[4].Err, ErrDependsOnFailed)
	require.EqualValues(t, len("a\n")*2+len("c\n")*2+len("v\n"), result.Bytes)
}

func TestRun_StepsForAWholeKindDoNotSkipEachOther(t *testing.T) {
	t.Parallel()
	steps := []engine.Step{
		shStep("routines", engine.Coverage{Kind: engine.CoverRoutines}, "exit 1"),
		shStep("views", engine.Coverage{Kind: engine.CoverViews}, "echo v"),
	}
	result, _, err := runPlan(t, Options{Steps: steps, Jobs: 1, ContinueOnError: true}, discard)
	require.NoError(t, err)
	require.Equal(t, engine.StatusFailed, result.Steps[0].Status)
	require.Equal(t, engine.StatusDone, result.Steps[1].Status)
}

// A step that covers the whole selection is one every later step builds on:
// rows loaded after the tables could not be replaced would be added to the
// old ones.
// A step of things of their own is loaded by the program that carries on, which
// ends as if nothing were wrong. The step fails, and nothing else does.
func TestRun_PartOfAStepRefused(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	sh := func(script string) engine.ToolCall {
		return engine.ToolCall{Tool: "load", Args: []string{"-c", script}}
	}
	dir := t.TempDir()
	onward := sh("tee -a " + filepath.Join(dir, "got") + " >/dev/null; echo 'ERROR: p' >&2")
	steps := []engine.Step{
		shStep("schema", table("a"), "echo a"),
		shStep("routines", engine.Coverage{Kind: engine.CoverRoutines}, "echo r"),
		shStep("data", table("b"), "echo b"),
	}
	steps[1].Cleanup = "cleaned"
	result, err := Run(context.Background(), sb.Runtime(), Options{
		Steps: steps, Jobs: 1, Source: Dumps{Paths: shPaths}, ReduceError: reduce,
		Sink: Load{
			Call: sh("cat >/dev/null"), Path: "/bin/sh", Onward: &onward,
			Refused: func(stderr string) bool { return strings.HasPrefix(stderr, "ERROR") },
		},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]engine.Status{
		"schema a": engine.StatusDone, "routines": engine.StatusFailed, "data b": engine.StatusDone,
	}, statuses(result))
	require.ErrorIs(t, result.Steps[1].Err, proc.ErrRefused)
	require.EqualError(t, result.Steps[1].Err, "sh: part of it was refused: tool said: ERROR: p "+
		"(and cleaning up after it: sh: part of it was refused: tool said: ERROR: p)")
	require.Error(t, result.Err())
	got, err := os.ReadFile(filepath.Join(dir, "got"))
	require.NoError(t, err)
	require.Equal(t, "r\ncleaned", string(got), "what it leaves is cleaned up")
}

func TestRun_NothingFollowsAFailureOfTheWholeSelection(t *testing.T) {
	t.Parallel()
	all := engine.Coverage{Kind: engine.CoverAll}
	steps := []engine.Step{
		shStep("drop", all, "exit 1"),
		shStep("pre-data", all, "echo t"),
		shStep("data", table("a"), "echo a"),
		shStep("views", engine.Coverage{Kind: engine.CoverViews}, "echo v"),
	}
	result, _, err := runPlan(t, Options{Steps: steps, Jobs: 2, ContinueOnError: true}, discard)
	require.NoError(t, err)
	require.Equal(t, map[string]engine.Status{
		"drop": engine.StatusFailed, "pre-data": engine.StatusSkipped, "data a": engine.StatusSkipped, "views": engine.StatusSkipped,
	}, statuses(result))
	require.ErrorIs(t, result.Steps[2].Err, ErrDependsOnFailed)
}

func TestRun_PlanFilesArePrivateAndRemoved(t *testing.T) {
	t.Parallel()
	seen := filepath.Join(t.TempDir(), "seen")
	steps := []engine.Step{
		// The dump prints the file's path, mode, its directory's mode and
		// its content; the load keeps all that for the test.
		shStep("data", table("a"),
			"f="+engine.FileRef("source.cnf")+`; echo "$f"; ls -l "$f" | cut -c1-10; ls -ld "$(dirname "$f")" | cut -c1-10; cat "$f"; echo; echo "$PASSFILE"`),
	}
	steps[0].Dump.Env = []string{"PASSFILE=" + engine.FileRef("source.cnf")}
	result, _, err := runPlan(t, Options{Steps: steps, Jobs: 1, Files: map[string]string{"source.cnf": "password=hunter2"}},
		func(engine.Step) string { return "cat > " + seen })
	require.NoError(t, err)
	require.Equal(t, engine.StatusDone, result.Steps[0].Status, result.Steps[0].Err)

	got, err := os.ReadFile(seen)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	require.Len(t, lines, 5)
	require.True(t, strings.HasSuffix(lines[0], "/source.cnf"), lines[0])
	require.Equal(t, "-rw-------", lines[1])
	require.Equal(t, "drwx------", lines[2])
	require.Equal(t, "password=hunter2", lines[3])
	require.Equal(t, lines[0], lines[4], "file references are replaced in the environment too")
	_, statErr := os.Stat(filepath.Dir(lines[0]))
	require.True(t, os.IsNotExist(statErr), "the private directory is still there")
}

func TestRun_StepsCutShortAreNotFailures(t *testing.T) {
	t.Parallel()
	// In plan order the slow step comes first; the one that fails is the
	// one to report.
	steps := []engine.Step{
		shStep("data", table("slow"), "sleep 30; echo late"),
		shStep("data", table("broken"), "echo 'no such column' >&2; exit 1"),
	}
	steps[0].Parallel, steps[1].Parallel = true, true
	start := time.Now()
	result, _, err := runPlan(t, Options{Steps: steps, Jobs: 2}, discard)
	require.NoError(t, err)
	require.Less(t, time.Since(start), 20*time.Second, "the slow step was not stopped")
	require.Equal(t, engine.StatusSkipped, result.Steps[0].Status)
	require.ErrorIs(t, result.Steps[0].Err, ErrInterrupted)
	require.Equal(t, engine.StatusFailed, result.Steps[1].Status)
	require.EqualError(t, result.Err(), "1 of 2 steps failed; first: data broken: sh: exit status 1: tool said: no such column")
}

func TestRun_ParallelStepsRunTogetherLargestFirst(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Each step waits until both have started, so they must run at once.
	step := func(name string, estimate int64) engine.Step {
		s := shStep("data", table(name), "touch "+dir+"/"+name+"; until [ -f "+dir+"/a ] && [ -f "+dir+"/b ]; do sleep 0.01; done; echo "+name)
		s.Parallel, s.Estimate = true, estimate
		return s
	}
	var mu sync.Mutex
	var order []string
	steps := []engine.Step{step("a", 1), step("b", 100)}
	sb := sandbox.NewSandbox(t, nil)
	result, err := Run(context.Background(), sb.Runtime(), Options{
		Steps: steps, Jobs: 2, Source: Dumps{Paths: shPaths}, Sink: loader(discard),
		OnEvent: func(e engine.Event) {
			if e.Kind == engine.EventStarted {
				mu.Lock()
				order = append(order, e.Covers.Table.Name)
				mu.Unlock()
			}
		},
	})
	require.NoError(t, err)
	require.NoError(t, result.Err())
	require.Equal(t, "b", order[0], "the largest step starts first")

}

func TestRun_CleanupIsSentToTheLoadOfAStepThatDidNotFinish(t *testing.T) {
	t.Parallel()
	seen := filepath.Join(t.TempDir(), "seen")
	// The load records what it is sent, and fails on anything but the
	// cleanup.
	load := func(s engine.Step) string {
		fail := "0"
		if s.Covers.Table.Name == "broken" {
			fail = "1"
		}
		return `input=$(cat); echo "$input" >> ` + seen + `; case "$input" in cleanup*) exit 0;; esac; exit ` + fail
	}
	step := func(name string) engine.Step {
		s := shStep("views", table(name), "echo "+name)
		s.Cleanup = "cleanup " + name + "\n"
		return s
	}
	result, _, err := runPlan(t, Options{Steps: []engine.Step{step("fine"), step("broken")}, Jobs: 1}, load)
	require.NoError(t, err)
	require.Equal(t, engine.StatusDone, result.Steps[0].Status)
	require.Equal(t, engine.StatusFailed, result.Steps[1].Status)

	content, err := os.ReadFile(seen)
	require.NoError(t, err)
	require.Equal(t, "fine\nbroken\ncleanup broken\n", string(content))
}

func TestRun_CleanupAlsoFollowsAnInterruption(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	dir := t.TempDir()
	seen, started := filepath.Join(dir, "seen"), filepath.Join(dir, "started")
	step := shStep("views", engine.Coverage{Kind: engine.CoverViews}, "touch "+started+"; sleep 30")
	step.Cleanup = "cleanup\n"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var result *Result
	var runErr error
	go func() {
		defer close(done)
		result, runErr = Run(ctx, sb.Runtime(), Options{
			Steps: []engine.Step{step}, Jobs: 1, Source: Dumps{Paths: shPaths},
			Sink: loader(func(engine.Step) string { return "cat >> " + seen }),
		})
	}()
	require.Eventually(t, func() bool { _, err := os.Stat(started); return err == nil }, 10*time.Second, 10*time.Millisecond)
	cancel()
	<-done
	require.ErrorIs(t, runErr, context.Canceled)
	require.ErrorIs(t, result.Steps[0].Err, ErrInterrupted)
	content, err := os.ReadFile(seen)
	require.NoError(t, err)
	require.Equal(t, "cleanup\n", string(content))
}

// A step reports the bytes it has moved while it runs, as the clock ticks.
func TestRun_ReportsBytesWhileRunning(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	rt := sb.Runtime()
	gate := filepath.Join(t.TempDir(), "go")

	// The dump writes half its stream, then waits to be let go.
	steps := []engine.Step{shStep("data", table("events"),
		"printf aaaa; while [ ! -f '"+gate+"' ]; do sleep 0.01; done; printf bbbb")}
	var (
		mu       sync.Mutex
		progress []int64
		finished []engine.Event
	)
	done := make(chan error, 1)
	var result *Result
	go func() {
		var err error
		result, err = Run(context.Background(), rt, Options{
			Steps: steps, Jobs: 1, Source: Dumps{Paths: shPaths}, Sink: loader(discard),
			OnEvent: func(e engine.Event) {
				mu.Lock()
				defer mu.Unlock()
				switch e.Kind {
				case engine.EventProgress:
					progress = append(progress, e.Bytes)
				case engine.EventFinished:
					finished = append(finished, e)
				}
			},
		})
		done <- err
	}()

	test, ok := rt.Clock().(*clock.TestClock)
	require.True(t, ok, "the sandbox's clock is a test clock")
	require.Eventually(t, func() bool {
		test.Advance(ReportInterval)
		mu.Lock()
		defer mu.Unlock()
		return len(progress) > 0 && progress[len(progress)-1] == 4
	}, 5*time.Second, 20*time.Millisecond, "half the stream is reported while the step runs")
	require.NoError(t, os.WriteFile(gate, nil, 0o600))
	require.NoError(t, <-done)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, engine.StatusDone, result.Steps[0].Status)
	require.EqualValues(t, 8, result.Steps[0].Bytes)
	require.EqualValues(t, 8, result.Bytes, "reports while running are not added to the total")
	require.Len(t, finished, 1)
	require.EqualValues(t, 8, finished[0].Bytes)
	require.Equal(t, engine.StatusDone, finished[0].Status)
}

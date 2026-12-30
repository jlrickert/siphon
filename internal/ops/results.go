package ops

import (
	"strconv"
	"strings"
	"time"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
)

// Duration is a length of time, written in JSON as Go writes durations
// ("1.25s") and read back the same way.
type Duration time.Duration

// String writes d as 1.25s.
func (d Duration) String() string { return time.Duration(d).Round(time.Millisecond).String() }

// MarshalText writes d as String does.
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// UnmarshalText reads a duration as Go writes one.
func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	*d = Duration(v)
	return err
}

// Notice is something a person should know about an operation.
type Notice struct {
	Code    string `json:"code"`
	Subject string `json:"subject,omitempty"`
	Text    string `json:"text"`
}

// Action is something an operation does besides moving data, which a dry run
// reports instead: a database made, a recovery backup taken.
type Action struct {
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	Text    string `json:"text"`
}

// Covers is what a step's output is: one table's, or a whole kind's.
type Covers struct {
	Kind  engine.CoverKind `json:"kind"`
	Table string           `json:"table,omitempty"`
}

// CoversOf is what an engine's coverage says.
func CoversOf(c engine.Coverage) Covers { return Covers{Kind: c.Kind, Table: c.Table.String()} }

// Label names what a step covers: its table, with its chunk when it is one of
// several, or the kind it covers as a whole.
func (c Covers) Label(chunk int) string {
	switch {
	case c.Table == "":
		return string(c.Kind)
	case chunk > 0:
		return c.Table + "#" + strconv.Itoa(chunk)
	}
	return c.Table
}

// PlannedStep is one step of a plan.
type PlannedStep struct {
	Index    int          `json:"index"`
	Phase    engine.Phase `json:"phase"`
	Covers   Covers       `json:"covers"`
	Chunk    int          `json:"chunk,omitempty"`
	Parallel bool         `json:"parallel,omitempty"`
	// Tool is the program that reads the step; empty for a restore, which
	// reads the backup's file.
	Tool string `json:"tool,omitempty"`
}

func planned(steps []engine.Step) []PlannedStep {
	out := make([]PlannedStep, 0, len(steps))
	for i, s := range steps {
		out = append(out, PlannedStep{
			Index: i, Phase: s.Phase, Covers: CoversOf(s.Covers), Chunk: s.Chunk, Parallel: s.Parallel, Tool: s.Dump.Tool,
		})
	}
	return out
}

// StepResult is how a step ended.
type StepResult struct {
	Index   int           `json:"index"`
	Phase   engine.Phase  `json:"phase"`
	Covers  Covers        `json:"covers"`
	Chunk   int           `json:"chunk,omitempty"`
	Status  engine.Status `json:"status"`
	Bytes   int64         `json:"bytes"`
	Elapsed Duration      `json:"elapsed"`
	// Error is why it failed or was skipped.
	Error string `json:"error,omitempty"`
}

// OneLine puts a client tool's message, which may span lines and rule off the
// statement it quotes, on one line.
func OneLine(message string) string {
	var parts []string
	for line := range strings.SplitSeq(message, "\n") {
		if line = strings.TrimSpace(line); strings.Trim(line, "-") != "" {
			parts = append(parts, line)
		}
	}
	return strings.Join(parts, " ")
}

// Report is what transfers, backups and restores have in common: the plan,
// and, once it ran, how each step ended.
type Report struct {
	// DryRun: nothing was run; Plan is what would be.
	DryRun bool `json:"dry_run"`
	// Jobs is how many steps run at once.
	Jobs    int           `json:"jobs"`
	Plan    []PlannedStep `json:"plan"`
	Notices []Notice      `json:"notices"`
	// Pending are what runs before anything moves.
	Pending []Action `json:"pending"`
	// Steps are how the steps ended; empty in a dry run.
	Steps []StepResult `json:"steps"`
	// Bytes is what moved, uncompressed.
	Bytes   int64    `json:"bytes"`
	Elapsed Duration `json:"elapsed"`
}

// newReport is the report of a job that is prepared.
func newReport(dryRun bool, jobs int, steps []engine.Step, notices []engine.Notice, pending []siphon.Action) Report {
	r := Report{DryRun: dryRun, Jobs: jobs, Plan: planned(steps), Pending: []Action{}, Steps: []StepResult{}}
	for _, a := range pending {
		r.Pending = append(r.Pending, Action(a))
	}
	r.notice(notices)
	return r
}

func (r *Report) notice(notices []engine.Notice) {
	r.Notices = make([]Notice, 0, len(notices))
	for _, n := range notices {
		r.Notices = append(r.Notices, Notice(n))
	}
}

// ran adds how the job went.
func (r *Report) ran(steps []siphon.StepOutcome, notices []engine.Notice, bytes int64, elapsed time.Duration) {
	r.notice(notices)
	r.Bytes, r.Elapsed = bytes, Duration(elapsed)
	for _, o := range steps {
		s := StepResult{
			Index: o.Step, Phase: o.Phase, Covers: CoversOf(o.Covers), Chunk: o.Chunk,
			Status: o.Status, Bytes: o.Bytes, Elapsed: Duration(o.Elapsed),
		}
		if o.Err != nil {
			s.Error = OneLine(o.Err.Error())
		}
		r.Steps = append(r.Steps, s)
	}
}

// Failed returns the steps that failed.
func (r *Report) Failed() []StepResult {
	var failed []StepResult
	for _, s := range r.Steps {
		if s.Status == engine.StatusFailed {
			failed = append(failed, s)
		}
	}
	return failed
}

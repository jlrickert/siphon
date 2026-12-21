package job

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon/engine"
	"github.com/stretchr/testify/require"
)

func TestGroups(t *testing.T) {
	t.Parallel()
	steps := []engine.Step{
		{Phase: "schema"}, {Phase: "schema"},
		{Phase: "data", Parallel: true}, {Phase: "data", Parallel: true}, {Phase: "data", Parallel: true},
		{Phase: "data"},
		{Phase: "data", Parallel: true},
		{Phase: "index", Parallel: true}, {Phase: "index", Parallel: true},
	}
	require.Equal(t, [][]int{{0}, {1}, {2, 3, 4}, {5}, {6}, {7, 8}}, groups(steps))
	require.Empty(t, groups(nil))
}

func TestJobs(t *testing.T) {
	t.Parallel()
	require.Equal(t, 7, Jobs(7))
	require.GreaterOrEqual(t, Jobs(0), 1)
	require.LessOrEqual(t, Jobs(0), AutoJobs)
}

func TestStepName(t *testing.T) {
	t.Parallel()
	require.Equal(t, "data orders#2", StepName("data", engine.Coverage{Kind: engine.CoverTable, Table: "orders"}, 2))
	require.Equal(t, "views", StepName("views", engine.Coverage{Kind: engine.CoverViews}, 0))
}

// memory is a source and sink of plain streams: each step's stream is its
// phase and table, written to one buffer.
func TestRun_ReadersAndWriters(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	steps := []engine.Step{
		{Phase: "data", Covers: engine.Coverage{Kind: engine.CoverTable, Table: "a"}, Prologue: "first\n"},
		{Phase: "data", Covers: engine.Coverage{Kind: engine.CoverTable, Table: "b"}},
		{Phase: "data", Covers: engine.Coverage{Kind: engine.CoverTable, Table: "c"}},
	}
	var out bytes.Buffer
	result, err := Run(context.Background(), sb.Runtime(), Options{
		Steps: steps, Jobs: 1, ContinueOnError: true,
		Source: SourceFunc(func(_ context.Context, u Unit) (Input, error) {
			switch u.Step.Covers.Table {
			case "b":
				return Input{}, errors.New("cannot open")
			case "c":
				return Input{Reader: strings.NewReader("third\n"), Done: func(error) error { return errors.New("cannot close") }}, nil
			}
			return Input{}, nil
		}),
		Sink: Writer{W: &out},
	})
	require.NoError(t, err)
	require.Equal(t, "first\nthird\n", out.String())
	require.Equal(t, engine.StatusDone, result.Steps[0].Status)
	require.EqualError(t, result.Steps[1].Err, "cannot open")
	// What a step's own cleanup reports fails the step.
	require.Equal(t, engine.StatusFailed, result.Steps[2].Status)
	require.EqualError(t, result.Steps[2].Err, "cannot close")
	require.EqualValues(t, len("first\nthird\n"), result.Bytes)

	failure := result.Err()
	require.EqualError(t, failure, "2 of 3 steps failed; first: data b: cannot open")
	var stepErr *StepError
	require.ErrorAs(t, failure, &stepErr)
	require.Equal(t, 1, stepErr.Step)
}

func TestRun_NeedsASourceAndASink(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	_, err := Run(context.Background(), sb.Runtime(), Options{Sink: Writer{W: &bytes.Buffer{}}})
	require.Error(t, err)
}

func TestRun_PlanFileNamesArePlain(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	_, err := Run(context.Background(), sb.Runtime(), Options{
		Files:  map[string]string{"../escape": "x"},
		Source: SourceFunc(func(context.Context, Unit) (Input, error) { return Input{}, nil }),
		Sink:   Writer{W: &bytes.Buffer{}},
	})
	require.ErrorContains(t, err, "plain file name")
}

func TestDumps(t *testing.T) {
	t.Parallel()
	upper := func(r io.Reader, w io.Writer) error { return nil }
	d := Dumps{
		Paths: map[string]string{"dump": "/opt/dump"},
		Rewrite: func(id engine.RewriteID) (engine.Rewrite, error) {
			if id == "upper" {
				return upper, nil
			}
			return nil, errors.New("no such rewrite")
		},
	}
	in, err := d.Input(context.Background(), Unit{
		Step:  engine.Step{Dump: engine.ToolCall{Tool: "dump", Args: []string{engine.FileRef("pw")}}, Rewrite: "upper"},
		Files: map[string]string{"pw": "/private/pw"},
	})
	require.NoError(t, err)
	require.Equal(t, "/opt/dump", in.Command.Path)
	require.Equal(t, []string{"/private/pw"}, in.Command.Args)
	require.NotNil(t, in.Rewrite)

	in, err = d.Input(context.Background(), Unit{Step: engine.Step{Prologue: "TRUNCATE x;"}})
	require.NoError(t, err)
	require.Nil(t, in.Command, "a step with no dump is only its prologue")

	_, err = d.Input(context.Background(), Unit{Step: engine.Step{Dump: engine.ToolCall{Tool: "other"}}})
	require.ErrorContains(t, err, "other")
	_, err = d.Input(context.Background(), Unit{Step: engine.Step{Rewrite: "lower"}})
	require.ErrorContains(t, err, "no such rewrite")
}

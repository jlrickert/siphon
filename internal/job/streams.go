package job

import (
	"context"
	"fmt"
	"io"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/proc"
)

// Dumps reads each step's stream from the step's dump command. A step with
// no dump command is only its prologue.
type Dumps struct {
	// Paths are the executables of the programs the steps name, by their
	// canonical names.
	Paths map[string]string
	// Rewrite returns the rewrite a step names (engine.Planner.Rewrite).
	Rewrite func(engine.RewriteID) (engine.Rewrite, error)
}

// Input returns the step's dump command.
func (d Dumps) Input(_ context.Context, u Unit) (Input, error) {
	var in Input
	if call := u.Step.Dump; call.Tool != "" {
		path, ok := d.Paths[call.Tool]
		if !ok {
			return Input{}, fmt.Errorf("%w: %s", proc.ErrToolNotFound, call.Tool)
		}
		command := proc.Prepare(call, path, u.Files)
		in.Command = &command
	}
	if id := u.Step.Rewrite; id != "" {
		if d.Rewrite == nil {
			return Input{}, fmt.Errorf("the step names rewrite %q and there is none", id)
		}
		rewrite, err := d.Rewrite(id)
		if err != nil {
			return Input{}, err
		}
		in.Rewrite = rewrite
	}
	return in, nil
}

// Load sends every step's stream to its own run of one load command.
type Load struct {
	Call engine.ToolCall
	// Path is the load program's executable.
	Path string
}

// Output returns the load command.
func (l Load) Output(_ context.Context, u Unit) (Output, error) {
	command := proc.Prepare(l.Call, l.Path, u.Files)
	return Output{Command: &command}, nil
}

// Writer sends every step's stream to one writer. The steps must run one
// at a time (Options.Jobs 1), as they are written in turn.
type Writer struct{ W io.Writer }

// Output returns the writer.
func (w Writer) Output(context.Context, Unit) (Output, error) { return Output{Writer: w.W}, nil }

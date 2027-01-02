package job

import (
	"context"
	"fmt"
	"io"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/proc"
)

// Dumps reads each step's stream from the step's dump command. A step with
// no dump command is only its prologue.
type Dumps struct {
	// Paths are the executables of the programs the steps name, by their
	// canonical names.
	Paths map[string]string
}

// Input returns the step's dump command.
func (d Dumps) Input(_ context.Context, u Unit) (Input, error) {
	in := Input{Rewrite: u.Step.Rewrite}
	if call := u.Step.Dump; call.Tool != "" {
		path, ok := d.Paths[call.Tool]
		if !ok {
			return Input{}, fmt.Errorf("%w: %s", proc.ErrToolNotFound, call.Tool)
		}
		command := proc.Prepare(call, path, u.Files)
		in.Command = &command
	}
	return in, nil
}

// Load sends every step's stream to its own run of one load command.
type Load struct {
	Call engine.ToolCall
	// Path is the load program's executable.
	Path string
	// Onward and Refused are the loader's (engine.Loader), run by the same
	// executable.
	Onward  *engine.ToolCall
	Refused func(stderr string) bool
}

// Output returns the load command.
func (l Load) Output(_ context.Context, u Unit) (Output, error) {
	if l.Onward != nil && u.Step.Covers.Kind.Separate() {
		command := proc.Prepare(*l.Onward, l.Path, u.Files)
		command.Refused = l.Refused
		return Output{Command: &command}, nil
	}
	command := proc.Prepare(l.Call, l.Path, u.Files)
	return Output{Command: &command}, nil
}

// Writer sends every step's stream to one writer. The steps must run one
// at a time (Options.Jobs 1), as they are written in turn.
type Writer struct{ W io.Writer }

// Output returns the writer.
func (w Writer) Output(context.Context, Unit) (Output, error) { return Output{Writer: w.W}, nil }

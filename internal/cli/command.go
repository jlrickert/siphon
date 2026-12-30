package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/jlrickert/siphon/internal/ops"
	"github.com/spf13/cobra"
)

// call is one operation as a command runs it.
type call[Req, Res any] struct {
	// op is the operation's name, for its envelope.
	op string
	// args puts the command's arguments, and flags that are not the request's,
	// into the request. Nil when there are none.
	args func(cmd *cobra.Command, args []string, req *Req) error
	do   func(ctx context.Context, o *ops.Ops, req Req) (*Res, error)
	// text writes a result for a person: what was asked for to out, and what
	// goes with it to errOut. failed is the call's error, when it returned a
	// result all the same.
	text func(out, errOut io.Writer, r *Res, failed error) error
}

// opKey is the annotation that names a command's operation.
const opKey = "siphon:op"

// operation is the operation a command runs, or the command's name when it runs
// none.
func operation(cmd *cobra.Command) string {
	if op, ok := cmd.Annotations[opKey]; ok {
		return op
	}
	return cmd.Name()
}

// command makes cmd run c, with a flag for each field of its request.
func command[Req, Res any](app *App, cmd *cobra.Command, c call[Req, Res]) *cobra.Command {
	var req Req
	keys := bindRequest(cmd.Flags(), &req)
	cmd.Annotations = map[string]string{opKey: c.op}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if g, ok := any(&req).(*ops.TransferRequest); ok {
			g.Given = given(cmd.Flags(), keys)
		}
		if c.args != nil {
			if err := c.args(cmd, args, &req); err != nil {
				return err
			}
		}
		o, err := app.ops()
		if err != nil {
			return err
		}
		r, err := c.do(cmd.Context(), o, req)
		if app.asJSON {
			return errors.Join(app.envelope(c.op, r, err), err)
		}
		if r == nil {
			return err
		}
		return errors.Join(c.text(app.console.out(), app.console.err(), r, err), err)
	}
	return cmd
}

// envelope writes the result and error of op as JSON.
func (a *App) envelope(op string, result any, err error) error {
	a.printed = true
	enc := json.NewEncoder(a.console.out())
	enc.SetIndent("", "  ")
	return enc.Encode(ops.NewEnvelope(op, result, err))
}

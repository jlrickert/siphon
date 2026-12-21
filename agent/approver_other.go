//go:build !darwin

package agent

import (
	"io"

	"github.com/jlrickert/cli-toolkit/broker"
)

// DefaultApprover asks in the terminal in and out. Without one, nobody is
// asked and an entry that needs a yes is refused. A dialog is only shown
// on a Mac.
func DefaultApprover(in io.Reader, out io.Writer) broker.Approver {
	var term broker.Approver
	if in != nil && out != nil {
		term = broker.Terminal(in, out)
	}
	return broker.First(term)
}

//go:build darwin

package agent

import (
	"io"

	"github.com/jlrickert/cli-toolkit/broker"
)

// DefaultApprover asks with a dialog on the Mac's screen, and in the
// terminal in and out when there is no screen to show one on (over SSH).
// With neither, nobody is asked and an entry that needs a yes is refused.
func DefaultApprover(in io.Reader, out io.Writer) broker.Approver {
	var term broker.Approver
	if in != nil && out != nil {
		term = broker.Terminal(in, out)
	}
	return broker.First(broker.Dialog(), term)
}

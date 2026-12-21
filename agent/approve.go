package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/siphon/secret"
)

// approvalTitle names who asks.
const approvalTitle = "siphon: a database login is asked for"

// prompt is the question a person is asked about a request. Every word of
// it is the agent's, from the vault and from what the system says of the
// caller, except the purpose, which is shown as the caller's own claim.
func prompt(p Pending, e secret.Entry) broker.Prompt {
	var b strings.Builder
	fmt.Fprintf(&b, "%s asks to log in with the password of %q", p.Caller, p.Entry)
	fmt.Fprintf(&b, "\nto %s %s@%s", e.Bound.Kind, e.Bound.User, e.Bound.Address())
	if !e.Bound.SSH.IsZero() {
		fmt.Fprintf(&b, ", through the SSH host %s", e.Bound.SSH)
	}
	if p.Database != "" {
		fmt.Fprintf(&b, ", database %s.", plain(p.Database))
	} else {
		b.WriteString(", the server itself.")
	}
	if p.Purpose != "" {
		fmt.Fprintf(&b, "\nIt says, in its own words: %q", p.Purpose)
	}
	if e.Policy == secret.PolicyOnce {
		b.WriteString("\nA yes lets any program use this entry until the agent is locked.")
	}
	return broker.Prompt{Title: approvalTitle, Text: b.String()}
}

// approvals asks one question at a time: two dialogs at once, or two
// questions in one terminal, could have their answers swapped.
type approvals struct {
	approver broker.Approver
	turn     chan struct{}
}

func newApprovals(a broker.Approver) *approvals {
	return &approvals{approver: a, turn: make(chan struct{}, 1)}
}

// ask asks p, waiting its turn until ctx ends. It returns
// broker.ErrUnavailable when there is no way to ask.
func (s *approvals) ask(ctx context.Context, p broker.Prompt) (bool, error) {
	if s.approver == nil {
		return false, broker.ErrUnavailable
	}
	select {
	case s.turn <- struct{}{}:
	case <-ctx.Done():
		return false, context.Cause(ctx)
	}
	defer func() { <-s.turn }()
	return s.approver.Approve(ctx, p)
}

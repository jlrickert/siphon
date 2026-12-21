package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/siphon/agent"
	"github.com/jlrickert/siphon/transport"
)

// AgentStatus is what the agent says about itself. It holds no password.
type AgentStatus = agent.Status

// AgentRequest is an agent command: status, lock and stop take nothing.
type AgentRequest struct{}

// AgentStatusResult is the agent's status and its socket.
type AgentStatusResult struct {
	Socket string `json:"socket"`
	AgentStatus
}

// AgentDoneResult says which agent was told.
type AgentDoneResult struct {
	Socket string `json:"socket"`
}

func (o *Ops) agentClient() (*agent.Client, string, error) {
	socket, err := o.AgentSocket()
	if err != nil {
		return nil, "", err
	}
	return agent.NewClient(socket), socket, nil
}

// AgentStatus asks the agent how it is: locked or not, its entries while
// unlocked, what waits and the sessions it serves.
func (o *Ops) AgentStatus(ctx context.Context, _ Invocation, _ AgentRequest) (*AgentStatusResult, error) {
	c, socket, err := o.agentClient()
	if err != nil {
		return nil, wrap(OpAgentStatus, err)
	}
	s, err := c.Status(ctx)
	if err != nil {
		return nil, wrap(OpAgentStatus, err)
	}
	return &AgentStatusResult{Socket: socket, AgentStatus: s}, nil
}

// AgentUnlock unlocks the agent with the vault's passphrase, asked through
// Invocation.AskSecret only once the agent is known to be there.
func (o *Ops) AgentUnlock(ctx context.Context, inv Invocation, _ AgentRequest) (*AgentDoneResult, error) {
	err := o.agentDo(ctx, func(c *agent.Client) error {
		if _, err := c.Status(ctx); err != nil {
			return err
		}
		passphrase, err := ask(inv, "Passphrase of the vault: ")
		if err != nil {
			return err
		}
		defer clear(passphrase)
		return c.Unlock(ctx, passphrase)
	})
	return o.agentDone(OpAgentUnlock, err)
}

// AgentLock locks the agent: it forgets the passwords and ends every
// session.
func (o *Ops) AgentLock(ctx context.Context, _ Invocation, _ AgentRequest) (*AgentDoneResult, error) {
	return o.agentDone(OpAgentLock, o.agentDo(ctx, func(c *agent.Client) error { return c.Lock(ctx) }))
}

// AgentStop stops the agent.
func (o *Ops) AgentStop(ctx context.Context, _ Invocation, _ AgentRequest) (*AgentDoneResult, error) {
	return o.agentDone(OpAgentStop, o.agentDo(ctx, func(c *agent.Client) error { return c.Stop(ctx) }))
}

func (o *Ops) agentDo(_ context.Context, fn func(*agent.Client) error) error {
	c, _, err := o.agentClient()
	if err != nil {
		return err
	}
	return fn(c)
}

func (o *Ops) agentDone(op string, err error) (*AgentDoneResult, error) {
	if err != nil {
		return nil, wrap(op, err)
	}
	socket, _ := o.AgentSocket()
	return &AgentDoneResult{Socket: socket}, nil
}

// AgentRunRequest runs the agent.
type AgentRunRequest struct {
	// Wait is how long a request waits to be unlocked and answered.
	Wait time.Duration `json:"wait,omitempty" yaml:"-" jsonschema:"how long a request waits for the agent to be unlocked and for a yes; no answer is a no"`
}

// AgentRunOptions are what only the process that runs the agent gives.
type AgentRunOptions struct {
	// Approver asks a person about the entries that need a yes. Nil asks
	// nobody, and those entries are refused.
	Approver broker.Approver
	// Logger receives the agent's audit log. Nil is the runtime's.
	Logger *slog.Logger
	// Ready is told the socket once the agent is about to listen on it.
	Ready func(socket, vault string)
}

// AgentRun runs the agent in this process until ctx ends or it is asked to
// stop. It starts locked. The caller hardens the process first
// (broker.Harden). SSH hosts are reached by the transport package without
// prompting: nobody is at the agent's terminal to answer ssh.
func (o *Ops) AgentRun(ctx context.Context, _ Invocation, req AgentRunRequest, opts AgentRunOptions) error {
	socket, err := o.AgentSocket()
	if err != nil {
		return wrap(OpAgentRun, err)
	}
	a, err := agent.New(agent.Options{
		Runtime: o.rt, Vault: o.VaultPath(), Socket: socket, Approver: opts.Approver,
		Hopper: transport.New(o.rt, transport.Options{}), Wait: req.Wait, Logger: opts.Logger,
	})
	if err != nil {
		return wrap(OpAgentRun, err)
	}
	if opts.Ready != nil {
		opts.Ready(socket, o.VaultPath())
	}
	err = a.Serve(ctx)
	if errors.Is(err, broker.ErrInUse) {
		err = fmt.Errorf("%w: an agent is already running on %s", err, socket)
	}
	return wrap(OpAgentRun, err)
}

// DefaultApprover asks a person about the entries that need a yes: a
// dialog on a Mac, and the terminal in and out when they are given. Nil
// for both asks only where there is a dialog.
func DefaultApprover(in io.Reader, out io.Writer) broker.Approver {
	if in == nil || out == nil {
		return agent.DefaultApprover(nil, nil)
	}
	return agent.DefaultApprover(in, out)
}

// AgentLog is the file a detached agent writes its log to, in siphon's
// state directory, as the runtime reads it.
func (o *Ops) AgentLog() string {
	return filepath.Join(o.cfg.Paths.StateRoot, "agent", "agent.log")
}

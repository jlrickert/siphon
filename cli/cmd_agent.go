package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/siphon/ops"
	"github.com/spf13/cobra"
)

func newAgentCmd(app *App) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Hold the vault open and log in for siphon",
		Long: "The agent holds the vault open, and for a siphon command that connects to\n" +
			"a connection with secret: NAME it logs in itself and hands the command a\n" +
			"socket that is logged in already: the password never leaves the agent. It\n" +
			"starts locked. An entry set to ask is used only after a yes, in a dialog or\n" +
			"at the agent's terminal.\n\n" +
			"Any program you run can ask the agent, an AI included. An entry that does\n" +
			"not ask is used by any of them.\n\n" +
			"Its socket is SIPHON_AGENT_SOCK, or agent/agent.sock in siphon's state\n" +
			"directory.",
	}
	cmd.AddCommand(
		newAgentRunCmd(app), newAgentStartCmd(app), newAgentStopCmd(app),
		newAgentStatusCmd(app), newAgentUnlockCmd(app), newAgentLockCmd(app),
	)
	return cmd
}

func newAgentRunCmd(app *App) *cobra.Command {
	var (
		req ops.AgentRunRequest
		log string
	)
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the agent in the foreground",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			out := app.Console.Err()
			if log != "" {
				w, err := app.Runtime.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
				if err != nil {
					return err
				}
				defer func() { _ = w.Close() }()
				out = w
			}
			logger := slog.New(slog.NewTextHandler(out, nil))
			harden := app.opts.harden
			if harden == nil {
				harden = broker.Harden
			}
			if err := harden(); err != nil && !errors.Is(err, errors.ErrUnsupported) {
				logger.Warn("other processes could not be kept out of the agent's memory", "err", err)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			err = o.AgentRun(ctx, app.invocation(), req, ops.AgentRunOptions{
				Approver: app.approver(log == ""),
				Logger:   logger,
				Ready: func(socket, vault string) {
					logger.Info("the agent is locked; siphon agent unlock unlocks it", "socket", socket, "vault", vault)
				},
			})
			if err == nil {
				logger.Info("stopped")
			}
			return err
		},
	}
	bindRequest(cmd.Flags(), &req)
	cmd.Flags().StringVar(&log, "log", "", "write the agent's log to FILE, and ask nothing at a terminal")
	_ = cmd.Flags().MarkHidden("log")
	return cmd
}

// approver is who the agent asks about an entry that needs a yes: the
// test's, or a dialog and, when there is one, the agent's own terminal.
func (a *App) approver(terminal bool) broker.Approver {
	if a.opts.approver != nil {
		return a.opts.approver
	}
	stream := a.Runtime.Stream()
	if terminal && a.Console.Interactive() {
		return ops.DefaultApprover(stream.In, stream.Err)
	}
	return ops.DefaultApprover(nil, nil)
}

func newAgentStartCmd(app *App) *cobra.Command {
	var req ops.AgentRunRequest
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start the agent in the background",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			inv := app.invocation()
			if s, err := o.AgentStatus(cmd.Context(), inv, ops.AgentRequest{}); err == nil {
				return fmt.Errorf("an agent is already running on %s", s.Socket)
			}
			exe, err := app.executable()
			if err != nil {
				return err
			}
			log := o.AgentLog()
			if err := app.Runtime.Mkdir(filepath.Dir(log), 0o700, true); err != nil {
				return err
			}
			hostLog, err := app.Runtime.HostPath(log)
			if err != nil {
				return err
			}
			args := []string{"agent", "run", "--log=" + hostLog}
			if req.Wait != 0 {
				args = append(args, "--wait="+req.Wait.String())
			}
			if app.configPath != "" {
				args = append(args, "--config="+app.configPath)
			}
			// Not tied to this command's context: the agent outlives it.
			run := exec.CommandContext(context.WithoutCancel(cmd.Context()), exe, args...)
			run.Env = app.Runtime.Environ()
			detach(run)
			if err := run.Start(); err != nil {
				return err
			}
			pid := run.Process.Pid
			_ = run.Process.Release()

			wait, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()
			for {
				s, err := o.AgentStatus(wait, inv, ops.AgentRequest{})
				if err == nil {
					return app.finishText(ops.OpAgentStatus, s, nil, func(out io.Writer) error {
						_, err := fmt.Fprintf(out, "Started the agent (pid %d) on %s. It is locked: siphon agent unlock unlocks it.\n", pid, s.Socket)
						return err
					})
				}
				select {
				case <-wait.Done():
					return fmt.Errorf("the agent did not start; what it said is in %s", hostLog)
				case <-time.After(50 * time.Millisecond):
				}
			}
		},
	}
	bindRequest(cmd.Flags(), &req)
	return cmd
}

func newAgentStopCmd(app *App) *cobra.Command {
	return agentDoneCmd(app, "stop", "Stop the agent", ops.OpAgentStop, "Stopped the agent.", (*ops.Ops).AgentStop)
}

func newAgentLockCmd(app *App) *cobra.Command {
	return agentDoneCmd(app, "lock", "Lock the agent: it forgets the passwords and ends every session",
		ops.OpAgentLock, "Locked.", (*ops.Ops).AgentLock)
}

func newAgentUnlockCmd(app *App) *cobra.Command {
	return agentDoneCmd(app, "unlock", "Unlock the agent with the vault's passphrase, read from the terminal",
		ops.OpAgentUnlock, "Unlocked.", (*ops.Ops).AgentUnlock)
}

func agentDoneCmd(app *App, use, short, op, said string,
	do func(*ops.Ops, context.Context, ops.Invocation, ops.AgentRequest) (*ops.AgentDoneResult, error),
) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			r, err := do(o, cmd.Context(), app.invocation(), ops.AgentRequest{})
			return app.finishText(op, r, err, func(out io.Writer) error {
				_, err := fmt.Fprintln(out, said)
				return err
			})
		},
	}
}

func newAgentStatusCmd(app *App) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Say whether the agent runs and is unlocked, and list its entries",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := app.Ops()
			if err != nil {
				return err
			}
			r, err := o.AgentStatus(cmd.Context(), app.invocation(), ops.AgentRequest{})
			return app.finish(ops.OpAgentStatus, r, err)
		},
	}
}

package cli_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/siphon/cli"
	"github.com/stretchr/testify/require"
)

// refuse is the test's approver: it says no, and keeps what it was shown.
type refuse struct {
	mu      sync.Mutex
	prompts []broker.Prompt
}

func (r *refuse) Approve(_ context.Context, p broker.Prompt) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prompts = append(r.prompts, p)
	return false, nil
}

// TestAgent runs an agent with agent run, in a sandbox of its own, and
// works it from another with the other agent commands. Nothing approves
// but the approver written here, and nothing reads a terminal.
func TestAgent(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(shortDir(t), "agent.sock")

	runner := newHarness(t)
	require.NoError(t, runner.rt.Set("SIPHON_VAULT", "vault"))
	require.NoError(t, runner.rt.Set("SIPHON_AGENT_SOCK", socket))
	read, _ := reader("pass phrase", "pass phrase", "s3cret")
	_, _, err := runner.runWith("", []cli.Option{read}, "secret", "set", "shop", "--for", "dev")
	require.NoError(t, err)

	user := newHarness(t)
	require.NoError(t, user.rt.Set("SIPHON_AGENT_SOCK", socket))

	out, _, err := user.run("agent", "status", "--json")
	require.Error(t, err)
	require.Equal(t, "agent-not-running", readEnvelope(t, out).Error.Code)

	approver := &refuse{}
	hardened := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, _, err := runner.runWith("", []cli.Option{
			cli.WithApprover(approver),
			cli.WithHarden(func() error { hardened <- struct{}{}; return nil }),
		}, "agent", "run", "--wait", "1m")
		done <- err
	}()
	require.Eventually(t, func() bool {
		_, _, err := user.run("agent", "status")
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	<-hardened

	out, _, err = user.run("agent", "status")
	require.NoError(t, err)
	require.Contains(t, out, "is locked")

	_, _, err = user.run("agent", "start")
	require.Error(t, err, "one is running already")

	_, stderr, err := user.run("agent", "unlock")
	require.Error(t, err)
	require.Contains(t, stderr, "terminal")

	read, _ = reader("wrong")
	out, _, err = user.runWith("", []cli.Option{read}, "agent", "unlock", "--json")
	require.Error(t, err)
	require.Equal(t, "agent-wrong-passphrase", readEnvelope(t, out).Error.Code)

	read, a := reader("pass phrase")
	out, _, err = user.runWith("", []cli.Option{read}, "agent", "unlock")
	require.NoError(t, err)
	require.Equal(t, "Unlocked.\n", out)
	require.Equal(t, []string{"Passphrase of the vault: "}, a.prompts)

	out, _, err = user.run("agent", "status")
	require.NoError(t, err)
	require.Contains(t, out, "is unlocked")
	require.Contains(t, out, "shop")

	out, _, err = user.run("agent", "lock")
	require.NoError(t, err)
	require.Equal(t, "Locked.\n", out)

	out, _, err = user.run("agent", "stop")
	require.NoError(t, err)
	require.Equal(t, "Stopped the agent.\n", out)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the agent did not stop")
	}
}

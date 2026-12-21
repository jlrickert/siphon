//go:build integration

package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/ops"
	"github.com/stretchr/testify/require"
)

// These tests run the repository's own .siphon/config.yaml against the
// stack, in its tools container: every connection it names answers, and a
// vault the seed fills (in a directory of the test's own, never the stack's
// /state/vault) lets an agent log in to every *-vault connection. They only
// read.

// approver says yes and remembers what it was asked.
type approver struct {
	mu    sync.Mutex
	asked []string
}

func (a *approver) Approve(_ context.Context, p broker.Prompt) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, p.Text)
	return true, nil
}

func (a *approver) questions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.asked...)
}

// syncBuffer is a buffer the agent writes, from goroutines of its own,
// while the test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// stackOps is ops on the repository's configuration alone, with a vault
// and an agent socket of the test's own.
func stackOps(t *testing.T) (*ops.Ops, *toolkit.Runtime, *syncBuffer) {
	t.Helper()
	if os.Getenv(envState) == "" {
		t.Skip("runs in the stack's tools container (mise run test:integration)")
	}
	home := t.TempDir()
	state := filepath.Join(home, "state")
	socketDir, err := os.MkdirTemp("/tmp", "seedvault")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })

	rt, err := toolkit.NewTestRuntime("", home, "root")
	require.NoError(t, err)
	require.NoError(t, rt.Set("PATH", os.Getenv("PATH")))
	require.NoError(t, rt.Set(envState, state))
	require.NoError(t, rt.Set(ops.EnvVault, filepath.Join(state, "vault")))
	require.NoError(t, rt.Set(ops.EnvAgentSocket, filepath.Join(socketDir, "agent.sock")))
	out := &syncBuffer{}
	require.NoError(t, rt.SetStream(&toolkit.Stream{In: &bytes.Buffer{}, Out: out, Err: out}))

	configPath, err := filepath.Abs(filepath.Join("..", "..", ".siphon", "config.yaml"))
	require.NoError(t, err)
	opts := ops.Options{Runtime: rt, ConfigPath: configPath, VaultParams: cheap}
	require.NoError(t, seed(testContext(t), rt, opts))
	o, err := ops.New(opts)
	require.NoError(t, err)
	return o, rt, out
}

// Every connection of the stack's configuration that keeps its password
// in the file answers: the servers, the ones behind the SSH host, and the
// SQLite file.
func TestStackConfig_EveryConnectionAnswers(t *testing.T) {
	o, _, _ := stackOps(t)
	refs := []string{"src", "dst", "pg-src", "pg-dst", "dst-server", "pg-dst-server", "remote", "remote-pg", "lite"}
	result, err := o.Ping(testContext(t), ops.Invocation{CommandLine: t.Name()}, ops.PingRequest{Targets: refs})
	for _, c := range result.Connections {
		require.True(t, c.OK, "%s: %v (lite needs mise run seed)", c.Ref, c.Error)
	}
	require.NoError(t, err)
}

// An agent on the vault the seed filled logs in to every *-vault
// connection: the entries are bound to their addresses. It asks about the
// destinations and nobody about the sources.
func TestStackConfig_TheSeededVaultServesEveryVaultConnection(t *testing.T) {
	o, _, out := stackOps(t)
	ctx := testContext(t)
	ask := &approver{}
	log := &syncBuffer{}
	done := make(chan error, 1)
	agentCtx, cancel := context.WithCancel(ctx)
	go func() {
		done <- o.AgentRun(agentCtx, ops.Invocation{}, ops.AgentRunRequest{}, ops.AgentRunOptions{
			Approver: ask, Logger: slog.New(slog.NewTextHandler(log, nil)),
		})
	}()
	// stopAgent ends the agent and waits for it, so that nothing of it
	// writes any more: its sessions log their end after Ping returns.
	var stopped sync.Once
	stopAgent := func() {
		stopped.Do(func() {
			cancel()
			require.NoError(t, <-done)
		})
	}
	t.Cleanup(stopAgent)
	require.Eventually(t, func() bool {
		_, err := o.AgentStatus(ctx, ops.Invocation{}, ops.AgentRequest{})
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	_, err := o.AgentUnlock(ctx, ops.Invocation{AskSecret: func(string) ([]byte, error) { return []byte(passphrase), nil }}, ops.AgentRequest{})
	require.NoError(t, err)

	refs := []string{}
	for _, e := range entries {
		refs = append(refs, e.For)
	}
	result, err := o.Ping(ctx, ops.Invocation{CommandLine: t.Name()}, ops.PingRequest{Targets: refs})
	for _, c := range result.Connections {
		require.True(t, c.OK, "%s: %v", c.Ref, c.Error)
	}
	require.NoError(t, err)

	questions := ask.questions()
	require.Len(t, questions, 2, "the destinations are asked about, the sources not")
	joined := strings.Join(questions, "\n")
	require.Contains(t, joined, "siphon@maria-dst:3306")
	require.Contains(t, joined, "siphon@pg-dst:5432")
	require.NotContains(t, joined, "maria-src")

	stopAgent()
	require.NotContains(t, log.String()+out.String(), stackPassword)
}

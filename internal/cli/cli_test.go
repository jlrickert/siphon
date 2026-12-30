package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/internal/cli"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/internal/ops"
	"github.com/jlrickert/siphon/internal/opstest"
	"github.com/stretchr/testify/require"
)

// The fake engine's tools are this test binary, run again.
func TestMain(m *testing.M) {
	fakeengine.RunToolIfAsked()
	os.Exit(m.Run())
}

var testBuild = cli.Build{Version: "1.2.3", License: "the license text\n"}

// harness is the command line on the fake engines.
type harness struct {
	*opstest.Harness
	t *testing.T
	// ctx, in and options are what the next commands run with.
	ctx     context.Context
	in      string
	options []cli.Option
}

func newHarness(t *testing.T) *harness {
	return &harness{
		Harness: opstest.New(t), t: t, ctx: context.Background(),
		options: []cli.Option{cli.WithOps(opstest.UseFakes)},
	}
}

// run runs a command line. Standard output and standard error are returned
// apart, because which one a line goes to is part of what a command promises.
func (h *harness) run(args ...string) (stdout, stderr string, err error) {
	h.t.Helper()
	var out, errOut bytes.Buffer
	in := bytes.NewBufferString(h.in)
	require.NoError(h.t, h.Runtime.SetStream(&toolkit.Stream{In: in, Out: &out, Err: &errOut}))
	err = cli.Run(h.ctx, h.Runtime, testBuild, args, h.options...)
	require.NotContains(h.t, out.String()+errOut.String(), opstest.Password)
	return out.String(), errOut.String(), err
}

// ok runs a command line that must succeed.
func (h *harness) ok(args ...string) (stdout, stderr string) {
	h.t.Helper()
	out, errOut, err := h.run(args...)
	require.NoError(h.t, err)
	return out, errOut
}

// fails runs a command line that must fail, and returns its standard error.
func (h *harness) fails(args ...string) string {
	h.t.Helper()
	_, errOut, err := h.run(args...)
	require.Error(h.t, err, args)
	require.Contains(h.t, errOut, "Error: ")
	return errOut
}

// envelope is what --json prints.
type envelope struct {
	Version int             `json:"siphon"`
	Op      string          `json:"op"`
	OK      bool            `json:"ok"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// json runs a command line with --json, whose standard output is one envelope
// whatever happens.
func (h *harness) json(args ...string) envelope {
	h.t.Helper()
	out, _, err := h.run(append(args, "--json")...)
	var env envelope
	require.NoError(h.t, json.Unmarshal([]byte(out), &env), out)
	require.Equal(h.t, ops.EnvelopeVersion, env.Version)
	require.Equal(h.t, err == nil, env.OK)
	require.Equal(h.t, err != nil, env.Error != nil)
	return env
}

func TestVersion(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	out, errOut := h.ok("version")
	require.Equal(t, "siphon 1.2.3\n", out)
	require.Empty(t, errOut)
	out, _ = h.ok("--version")
	require.Contains(t, out, "1.2.3")
	out, _ = h.ok("version", "--license")
	require.Equal(t, testBuild.License, out)
}

func TestRun_AnErrorGoesToStandardError(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	out, errOut, err := h.run("no-such-command")
	require.Error(t, err)
	require.Empty(t, out)
	require.Contains(t, errOut, "Error: unknown command")
}

func TestRun_NeedsARuntime(t *testing.T) {
	t.Parallel()
	require.Error(t, cli.Run(context.Background(), nil, testBuild, nil))
}

// With --json every error is an envelope, a command line that cannot be read
// included, wherever --json is on it.
func TestJSON_EveryErrorIsAnEnvelope(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for _, tc := range []struct {
		op, code string
		args     []string
	}{
		{"inspect", "no-such-connection", []string{"inspect", "nosuch"}},
		{"inspect", "invalid-request", []string{"inspect", "dev", "--nope"}},
		{"inspect", "invalid-request", []string{"inspect", "a", "b", "c"}},
		{"query", "invalid-request", []string{"sql", "dev:shop"}},
		{"backup-extract", "invalid-request", []string{"backup", "extract", "x"}},
		{"transfer", "invalid-request", []string{"transfer", "--limit", "many"}},
		{"siphon", "invalid-request", []string{"no-such-command"}},
	} {
		env := h.json(tc.args...)
		require.Equal(t, tc.op, env.Op, tc.args)
		require.Equal(t, tc.code, env.Error.Code, tc.args)
		require.NotEmpty(t, env.Error.Message)
	}
	h.Write("bad.yaml", "nope: 1\n")
	require.Equal(t, "config", h.json("conn", "list", "--config", "bad.yaml").Error.Code)
}

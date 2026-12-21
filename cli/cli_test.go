package cli_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/cli"
	"github.com/stretchr/testify/require"
)

var testBuild = cli.Build{Version: "1.2.3", License: "the license text\n"}

// run executes one command line in the sandbox. Standard output and standard
// error are returned apart, because which one a line goes to is part of what
// a command promises.
func run(t *testing.T, sb *sandbox.Sandbox, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runWith(t, sb, "", nil, args...)
}

// runWith runs one command line with standard input in and the options
// given.
func runWith(t *testing.T, sb *sandbox.Sandbox, in string, opts []cli.Option, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runContext(context.Background(), t, sb, in, opts, args...)
}

// runContext is runWith under ctx, as main's interrupt would cancel it.
func runContext(ctx context.Context, t *testing.T, sb *sandbox.Sandbox, in string, opts []cli.Option, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	rt := sb.Runtime()
	var out, errOut bytes.Buffer
	require.NoError(t, rt.SetStream(&toolkit.Stream{In: bytes.NewBufferString(in), Out: &out, Err: &errOut}))
	err = cli.Run(ctx, rt, testBuild, args, opts...)
	return out.String(), errOut.String(), err
}

func TestRun_Version(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)

	stdout, stderr, err := run(t, sb, "version")
	require.NoError(t, err)
	require.Equal(t, "siphon 1.2.3\n", stdout)
	require.Empty(t, stderr)

	stdout, _, err = run(t, sb, "--version")
	require.NoError(t, err)
	require.Contains(t, stdout, "1.2.3")
}

func TestRun_License(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)

	stdout, _, err := run(t, sb, "version", "--license")
	require.NoError(t, err)
	require.Equal(t, testBuild.License, stdout)
}

func TestRun_AnErrorGoesToStandardError(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)

	stdout, stderr, err := run(t, sb, "no-such-command")
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "Error: unknown command")
}

func TestRun_NeedsARuntime(t *testing.T) {
	t.Parallel()
	require.Error(t, cli.Run(context.Background(), nil, testBuild, nil))
}

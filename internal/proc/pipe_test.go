package proc

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/stretchr/testify/require"
)

func sh(script string) *Command {
	return &Command{Path: "/bin/sh", Args: []string{"-c", script}}
}

func TestRunPipesSourceIntoSink(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	// Commands run on the host, so the file they write is a host file.
	target := filepath.Join(t.TempDir(), "out")
	var progress atomic.Int64

	n, err := Run(context.Background(), sb.Runtime(), Pipe{
		Prologue: "first\n",
		Source:   sh("printf 'a definer b\\n'"),
		Rewrite: func(r io.Reader, w io.Writer) error {
			data, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			_, err = w.Write(bytes.ReplaceAll(data, []byte(" definer"), nil))
			return err
		},
		Sink:     sh("cat > " + target),
		Progress: &progress,
	})
	require.NoError(t, err)
	require.EqualValues(t, len("first\na b\n"), n)
	require.Equal(t, n, progress.Load())
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "first\na b\n", string(got))
}

func TestRunWritesToOut(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	var out bytes.Buffer
	_, err := Run(context.Background(), sb.Runtime(), Pipe{Source: sh("echo $SECRET"), Out: &out})
	require.NoError(t, err)
	require.Equal(t, "\n", out.String())

	source := sh("echo $SECRET")
	source.Env = []string{"SECRET=hunter2"}
	out.Reset()
	_, err = Run(context.Background(), sb.Runtime(), Pipe{Source: source, Out: &out})
	require.NoError(t, err)
	require.Equal(t, "hunter2\n", out.String())
}

func TestRunReportsTheSourceFailureAndKillsTheSink(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	marker := filepath.Join(t.TempDir(), "finished")

	_, err := Run(context.Background(), sb.Runtime(), Pipe{
		Source: sh("echo partial; echo 'dump broke' >&2; exit 3"),
		// A sink left to finish would create the marker.
		Sink: sh("cat > /dev/null; sleep 1; touch " + marker),
	})
	require.ErrorContains(t, err, "dump broke")
	require.ErrorContains(t, err, "exit status 3")
	var toolErr *ToolError
	require.ErrorAs(t, err, &toolErr)
	require.Equal(t, "sh", toolErr.Program)
	_, statErr := os.Stat(marker)
	require.True(t, os.IsNotExist(statErr), "the sink ran to completion")
}

// A tool may be a wrapper that starts the client and waits for it. The
// client must not see its input end either.
func TestRunKillsWhatAWrapperStarted(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	marker := filepath.Join(t.TempDir(), "finished")
	wrapper := sh("(cat > /dev/null; touch " + marker + "); true")

	_, err := Run(context.Background(), sb.Runtime(), Pipe{Source: sh("echo partial; exit 3"), Sink: wrapper})
	require.ErrorContains(t, err, "exit status 3")

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	_, err = Run(ctx, sb.Runtime(), Pipe{Source: sh("echo partial; sleep 30"), Sink: wrapper})
	require.Error(t, err)

	time.Sleep(500 * time.Millisecond)
	require.NoFileExists(t, marker)
}

func TestRunReportsTheSinkFailure(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	_, err := Run(context.Background(), sb.Runtime(), Pipe{
		// More than a pipe holds, so the source is still writing when the
		// sink goes away.
		Source: sh("yes line | head -c 4000000"),
		Sink:   sh("head -c 10 > /dev/null; echo 'ERROR 1146 no such table' >&2; exit 1"),
	})
	require.ErrorContains(t, err, "ERROR 1146 no such table")
}

func TestRunWithOnlyAPrologue(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	var out bytes.Buffer
	n, err := Run(context.Background(), sb.Runtime(), Pipe{Prologue: "TRUNCATE x;\n", Out: &out})
	require.NoError(t, err)
	require.EqualValues(t, 12, n)
	require.Equal(t, "TRUNCATE x;\n", out.String())
}

func TestRunFromAReader(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	target := filepath.Join(t.TempDir(), "out")
	n, err := Run(context.Background(), sb.Runtime(), Pipe{In: strings.NewReader("from a file\n"), Sink: sh("cat > " + target)})
	require.NoError(t, err)
	require.EqualValues(t, 12, n)
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "from a file\n", string(got))

	// A sink that rejects the stream is reported, not the broken pipe.
	_, err = Run(context.Background(), sb.Runtime(), Pipe{
		In:   io.LimitReader(neverEnding('x'), 4<<20),
		Sink: sh("echo 'ERROR 1064 syntax' >&2; exit 1"),
	})
	require.ErrorContains(t, err, "ERROR 1064 syntax")
}

func TestRunStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	marker := filepath.Join(t.TempDir(), "finished")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, sb.Runtime(), Pipe{Source: sh("sleep 30"), Sink: sh("cat > /dev/null; touch " + marker)})
		done <- err
	}()
	cancel()
	require.Error(t, <-done)
	_, statErr := os.Stat(marker)
	require.True(t, os.IsNotExist(statErr), "the sink ran to completion")
}

func TestOutput(t *testing.T) {
	t.Parallel()
	sb := sandbox.NewSandbox(t, nil)
	out, err := Output(context.Background(), sb.Runtime(), *sh("echo hunter2; echo more"))
	require.NoError(t, err)
	require.Equal(t, "hunter2\nmore\n", out)

	// What a failing program printed on standard output is never in the
	// error.
	_, err = Output(context.Background(), sb.Runtime(), *sh("echo hunter2; echo 'vault locked' >&2; exit 4"))
	require.ErrorContains(t, err, "vault locked")
	require.NotContains(t, err.Error(), "hunter2")
}

type neverEnding byte

func (b neverEnding) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

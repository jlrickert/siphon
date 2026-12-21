package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/clock"
	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/ops"
	"github.com/stretchr/testify/require"
)

// liveOn is a live line drawn into a buffer, as on a terminal width wide.
func liveOn(t *testing.T, buf *bytes.Buffer, width int) (*live, *toolkit.Runtime, *clock.TestClock) {
	t.Helper()
	rt := sandbox.NewSandbox(t, nil).Runtime()
	test, ok := rt.Clock().(*clock.TestClock)
	require.True(t, ok)
	l := &live{w: buf, width: func() int { return width }}
	l.start(rt)
	return l, rt, test
}

func TestLive_RedrawsInPlaceAndClears(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l, _, test := liveOn(t, &buf, 80)
	l.Set(func() string { return "working" })
	test.Advance(redraw)
	l.Println("a line above")
	l.Close()
	l.Close()

	out := buf.String()
	require.True(t, strings.HasPrefix(out, "\x1b[?25l"), "the cursor is hidden while drawing")
	require.Contains(t, out, "\r\x1b[2K⠋ working")
	require.Contains(t, out, "\r\x1b[2Ka line above\n")
	require.True(t, strings.HasSuffix(out, "\r\x1b[2K\x1b[?25h"), "it ends on a cleared line, cursor shown: %q", out)
}

func TestLive_FitsTheTerminal(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l, _, _ := liveOn(t, &buf, 20)
	l.Set(func() string { return strings.Repeat("x", 50) })
	l.Close()
	drawn := strings.TrimSuffix(strings.Split(buf.String(), "\x1b[2K")[1], "\r")
	require.Equal(t, "⠋ "+strings.Repeat("x", 16)+"…", drawn)
}

func event(kind engine.EventKind, step int, table string, bytes int64) engine.Event {
	return engine.Event{Kind: kind, Step: step, Phase: "data", Covers: engine.Coverage{Kind: "rows", Table: table}, Bytes: bytes, Total: 3}
}

func TestView_Live(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l, rt, _ := liveOn(t, &buf, 200)
	v := &view{rt: rt, w: &buf, steps: true, live: l, running: map[int]engine.Event{}}

	v.OnEvent(event(engine.EventStarted, 0, "events", 0))
	v.OnEvent(event(engine.EventStarted, 1, "orders", 0))
	v.OnEvent(event(engine.EventProgress, 0, "events", 2048))
	require.Contains(t, v.render(), "0/3 steps · 2.0 KiB · ")
	require.Contains(t, v.render(), "data events, data orders")

	done := event(engine.EventFinished, 1, "orders", 1024)
	done.Status, done.Elapsed, done.Finished = engine.StatusDone, time.Second, 1
	v.OnEvent(done)
	require.Contains(t, v.render(), "1/3 steps · 3.0 KiB")
	require.NotContains(t, v.render(), "orders")

	v.OnWait(ops.Wait{Entry: "shop", For: ops.WaitApproval, Until: rt.Clock().Now().Add(90 * time.Second)})
	require.Contains(t, v.render(), "Waiting for your yes to the password of shop")
	require.Contains(t, v.render(), "1:30 left")
	v.OnWait(ops.Wait{Entry: "shop", For: ops.WaitDone})
	require.Contains(t, v.render(), "1/3 steps")
	v.Close()
	require.Contains(t, buf.String(), stepLine(done)+"\n", "a finished step is printed above, as plain output prints it")
	require.Contains(t, buf.String(), "✓ Got a session for shop.")
}

// Off a terminal, a view is a plain line per finished step, and a line per
// wait.
func TestView_PlainOffATerminal(t *testing.T) {
	t.Parallel()
	rt := sandbox.NewSandbox(t, nil).Runtime()
	var got bytes.Buffer
	v := &view{rt: rt, w: &got, c: newConsole(rt, nil), steps: true, running: map[int]engine.Event{}}
	finished := event(engine.EventFinished, 0, "events", 2048)
	finished.Status, finished.Elapsed, finished.Finished, finished.Total = engine.StatusDone, time.Second, 1, 2
	failed := engine.Event{
		Kind: engine.EventFinished, Step: 1, Phase: "views", Covers: engine.Coverage{Kind: "views"},
		Status: engine.StatusFailed, Err: errors.New("no\n---\nsuch view"), Finished: 2, Total: 2,
	}
	for _, e := range []engine.Event{event(engine.EventStarted, 0, "events", 0), event(engine.EventProgress, 0, "events", 10), finished, failed} {
		v.OnEvent(e)
	}
	v.OnWait(ops.Wait{Entry: "shop", For: ops.WaitUnlock, Until: time.Date(2026, 1, 1, 10, 0, 0, 0, time.Local)})
	v.OnWait(ops.Wait{Entry: "shop", For: ops.WaitDone})
	v.Close()
	require.Equal(t, "[1/2] data     done     events  2.0 KiB  1s\n"+
		"[2/2] views    failed   views  no such view\n"+
		"Waiting for the agent to be unlocked: siphon agent unlock (until 10:00:00)\n"+
		"Got a session for shop.\n", got.String())
}

func TestCountdown(t *testing.T) {
	t.Parallel()
	require.Equal(t, "4:05", countdown(4*time.Minute+5*time.Second))
	require.Equal(t, "0:00", countdown(-time.Second))
	require.Equal(t, "[██░░]", bar(1, 2, 4))
	require.Equal(t, "[░░░░]", bar(0, 0, 4))
}

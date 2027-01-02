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
	"github.com/jlrickert/siphon/internal/ops"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

type inner struct {
	Deep string `json:"deep_one,omitempty" jsonschema:"a field of an embedded struct"`
}

type request struct {
	Name    string            `json:"name" flag:"-"`
	Text    string            `json:"text,omitempty" short:"x" jsonschema:"some text"`
	On      bool              `json:"on,omitempty"`
	Count   int               `json:"count,omitempty"`
	Big     int64             `json:"big,omitempty"`
	Tables  []string          `json:"tables,omitempty" flag:"table" short:"t"`
	Columns []string          `json:"columns,omitempty" flag:",array"`
	Where   map[string]string `json:"where,omitempty"`
	Hidden  string            `json:"-"`
	inner
}

func TestBindRequest(t *testing.T) {
	t.Parallel()
	var req request
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	keys := bindRequest(fs, &req)
	require.Nil(t, fs.Lookup("name"), "an argument is no flag")
	require.Nil(t, fs.Lookup("hidden"))
	require.Equal(t, "some text", fs.Lookup("text").Usage)

	require.NoError(t, fs.Parse([]string{
		"-x", "hello", "--on=false", "--count", "3", "--big", "9000000000",
		"-t", "a,b", "--table", "c", "--columns", "x,y", "--columns", "z",
		"--where", "orders=id IN (1, 2)", "--where", "items=1=1", "--deep-one", "d",
	}))
	require.Equal(t, request{
		Text: "hello", Count: 3, Big: 9000000000,
		Tables: []string{"a", "b", "c"}, Columns: []string{"x,y", "z"},
		Where: map[string]string{"orders": "id IN (1, 2)", "items": "1=1"},
		inner: inner{Deep: "d"},
	}, req)
	require.ElementsMatch(t, []string{"big", "columns", "count", "deep_one", "on", "tables", "text", "where"}, given(fs, keys))
	require.Error(t, fs.Parse([]string{"--where", "no-equals"}))
}

func TestBindRequest_Transfer(t *testing.T) {
	t.Parallel()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	bindRequest(fs, &ops.TransferRequest{})
	for _, name := range []string{
		"from", "to", "from-ssh", "to-password-env", "profile", "table", "exclude", "group",
		"include", "skip", "only", "limit", "since", "until", "time-column", "where", "structure-only", "data-only",
		"append", "keep-definer", "snapshot", "lock", "create-database", "backup-first", "jobs", "chunk-rows",
		"on-error", "dry-run",
	} {
		require.NotNil(t, fs.Lookup(name), name)
	}
	require.Nil(t, fs.Lookup("given"))
	require.Equal(t, "n", fs.Lookup("dry-run").Shorthand)
}

// liveOn is a live line drawn into a buffer, as on a terminal width wide.
func liveOn(t *testing.T, buf *bytes.Buffer, width int) (*live, *toolkit.Runtime, *clock.TestClock) {
	t.Helper()
	rt := sandbox.NewSandbox(t, nil).Runtime()
	test, ok := rt.Clock().(*clock.TestClock)
	require.True(t, ok)
	return startLive(rt, buf, func() int { return width }), rt, test
}

func TestLive_RedrawsInPlaceAndClears(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l, _, _ := liveOn(t, &buf, 80)
	l.set(func() string { return "working" })
	l.tick()
	l.println("a line above")
	l.close()

	out := buf.String()
	require.True(t, strings.HasPrefix(out, hideCursor))
	require.Contains(t, out, clearLine+"⠋ working")
	require.Contains(t, out, clearLine+"a line above\n⠋ working")
	require.True(t, strings.HasSuffix(out, clearLine+showCursor), "it ends on a cleared line, cursor shown: %q", out)
}

func TestLive_IsDrawnByTheClock(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l, _, test := liveOn(t, &buf, 80)
	asked := make(chan struct{}, 1)
	l.set(func() string {
		select {
		case asked <- struct{}{}:
		default:
		}
		return ""
	})
	test.Advance(redraw)
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Fatal("the line was not drawn")
	}
	l.close()
}

func TestLive_FitsTheTerminal(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l, _, _ := liveOn(t, &buf, 20)
	l.set(func() string { return strings.Repeat("x", 50) })
	l.tick()
	l.close()
	require.Contains(t, buf.String(), clearLine+"⠋ "+strings.Repeat("x", 16)+"…"+clearLine)
}

func event(kind engine.EventKind, step int, table string, bytes int64) engine.Event {
	return engine.Event{
		Kind: kind, Step: step, Phase: "data", Bytes: bytes, Total: 3,
		Covers: engine.Coverage{Kind: engine.CoverTable, Table: engine.Object{Name: table}},
	}
}

func finished(step int, table string, n int64, count int) engine.Event {
	e := event(engine.EventFinished, step, table, n)
	e.Status, e.Elapsed, e.Finished = engine.StatusDone, time.Second, count
	return e
}

func TestView_Live(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	l, rt, test := liveOn(t, &buf, 200)
	v := &view{rt: rt, w: &buf, live: l, begin: rt.Clock().Now()}
	require.Contains(t, v.render(), "Connecting and planning…")

	backup := finished(0, "orders", 512, 1)
	backup.Recovery, backup.Total = true, 1
	v.onEvent(backup)
	require.Contains(t, v.render(), "backing up first ")

	// The transfer's own steps are counted from nothing again.
	v.onEvent(event(engine.EventStarted, 0, "events", 0))
	v.onEvent(event(engine.EventStarted, 1, "orders", 0))
	v.onEvent(event(engine.EventProgress, 0, "events", 2048))
	require.Contains(t, v.render(), "0/3 steps · 2.0 KiB · 0s")
	require.NotContains(t, v.render(), "backing up")
	require.Contains(t, v.render(), "data events, data orders")

	done := finished(1, "orders", 1024, 1)
	v.onEvent(done)
	test.Advance(3 * time.Second)
	require.Contains(t, v.render(), "1/3 steps · 3.0 KiB · 1.0 KiB/s · 3s")
	require.NotContains(t, v.render(), "orders")
	v.close()
	require.Contains(t, buf.String(), stepLine(done)+"\n")
}

// Off a terminal a view is a plain line per finished step.
func TestView_PlainOffATerminal(t *testing.T) {
	t.Parallel()
	rt := sandbox.NewSandbox(t, nil).Runtime()
	var got bytes.Buffer
	v := &view{rt: rt, w: &got}
	failed := engine.Event{
		Kind: engine.EventFinished, Step: 1, Phase: "views", Covers: engine.Coverage{Kind: engine.CoverViews},
		Status: engine.StatusFailed, Err: errors.New("no\n---\nsuch view"), Finished: 3, Total: 3,
	}
	backup := finished(0, "orders", 512, 1)
	backup.Recovery, backup.Total = true, 1
	for _, e := range []engine.Event{backup, event(engine.EventStarted, 0, "events", 0), event(engine.EventProgress, 0, "events", 10), finished(0, "events", 2048, 1), failed} {
		v.onEvent(e)
	}
	v.close()
	require.Equal(t, "backup [1/1] data      done     orders  512 B  1s\n"+
		"[1/3] data      done     events  2.0 KiB  1s\n"+
		"[3/3] views     failed   views  no such view\n", got.String())
}

func TestBar(t *testing.T) {
	t.Parallel()
	require.Equal(t, "[██░░]", bar(1, 2, 4))
	require.Equal(t, "[░░░░]", bar(0, 0, 4))
}

func TestSizeOf(t *testing.T) {
	t.Parallel()
	for n, want := range map[int64]string{
		0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1536: "1.5 KiB",
		1<<20 - 1: "1.0 MiB", 1 << 20: "1.0 MiB", 1 << 40: "1.0 TiB", 1<<63 - 1: "8.0 EiB",
	} {
		require.Equal(t, want, sizeOf(n), n)
	}
}

func TestWriteRows(t *testing.T) {
	t.Parallel()
	write := func(form string, columns []string, rows ...[]string) string {
		var buf bytes.Buffer
		require.NoError(t, writeRows(&buf, form, &ops.QueryResult{Columns: columns, Rows: rows}))
		return buf.String()
	}
	people := []string{"id", "name", "email"}
	alice, bob := []string{"1", "Alice", "alice@example.com"}, []string{"2", "Bob, Jr.", "b@x"}
	require.Equal(t, "id  name      email\n--  ----      -----\n1   Alice     alice@example.com\n2   Bob, Jr.  b@x\n", write("table", people, alice, bob))
	require.Equal(t, "id,name,email\n1,Alice,alice@example.com\n2,\"Bob, Jr.\",b@x\n", write("csv", people, alice, bob))
	// Columns keep their order, and one that occurs twice both its values.
	require.JSONEq(t, `{"columns":["z","a","a"],"rows":[["1","2","NULL"]]}`, write("json", []string{"z", "a", "a"}, []string{"1", "2", engine.NullText}))
	// A value cannot break the layout, or reach the terminal as a command.
	require.Equal(t, "note\n----\na\\tb\\nc\\e\n", write("table", []string{"note"}, []string{"a\tb\nc\x1b"}))

	for form, want := range map[string]string{"table": "id\n--\n", "csv": "id\n", "json": `{"columns":["id"],"rows":[]}`} {
		require.Equal(t, strings.Join(strings.Fields(want), ""), strings.Join(strings.Fields(write(form, []string{"id"})), ""), form)
	}
}

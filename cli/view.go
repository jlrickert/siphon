package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/ops"
)

// view shows on standard error what a call is doing: the steps of a run
// as they finish, and what a request to the agent waits for. At a terminal
// it is a live line (what is being prepared, then a bar of steps with the
// bytes moved and the steps running, or the wait with its time left), with
// each finished step's line printed above it. Elsewhere, and with --json
// at a terminal too, it is plain lines: a line per finished step and per
// wait, on standard error, apart from the envelope on standard output.
type view struct {
	rt    *toolkit.Runtime
	w     io.Writer
	c     *Console
	steps bool
	plain bool

	mu        sync.Mutex
	live      *live
	preparing string
	begin     time.Time
	started   time.Time
	total     int
	finished  int
	doneBytes int64
	running   map[int]engine.Event
	order     []int
	waiting   *ops.Wait
	waited    bool
}

// newView returns the view of one call. preparing, when not empty, is what
// the live line says until the first step starts, and steps are shown.
func (a *App) newView(preparing string) *view {
	v := &view{
		rt: a.Runtime, w: a.Console.Err(), c: a.Console, steps: preparing != "", plain: a.asJSON,
		preparing: preparing, running: map[int]engine.Event{},
	}
	v.begin = v.rt.Clock().Now()
	if v.steps && !v.plain {
		if v.live = a.Console.Live(); v.live != nil {
			v.live.Set(v.render)
		}
	}
	return v
}

// invocation is the app's invocation, shown through this view.
func (a *App) invocationWith(v *view) ops.Invocation {
	inv := a.invocation()
	inv.OnWait = v.OnWait
	if v.steps {
		inv.OnEvent = v.OnEvent
	}
	return inv
}

// OnEvent takes a step's event.
func (v *view) OnEvent(e engine.Event) {
	v.mu.Lock()
	if v.started.IsZero() {
		v.started = v.rt.Clock().Now()
	}
	v.total, v.finished = e.Total, e.Finished
	var line string
	switch e.Kind {
	case engine.EventStarted, engine.EventProgress:
		if _, ok := v.running[e.Step]; !ok {
			v.order = append(v.order, e.Step)
		}
		v.running[e.Step] = e
	case engine.EventFinished:
		delete(v.running, e.Step)
		for i, s := range v.order {
			if s == e.Step {
				v.order = append(v.order[:i], v.order[i+1:]...)
				break
			}
		}
		v.doneBytes += e.Bytes
		line = stepLine(e)
	}
	l := v.live
	v.mu.Unlock()
	if line == "" {
		return
	}
	// The live line calls render under its own lock: never hold v.mu here.
	if l != nil {
		l.Println(line)
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	_, _ = fmt.Fprintln(v.w, line)
}

// OnWait takes what a request to the agent waits for.
func (v *view) OnWait(w ops.Wait) {
	v.mu.Lock()
	if w.For == ops.WaitDone {
		waited := v.waited
		v.waiting = nil
		l := v.live
		v.mu.Unlock()
		if !waited || w.Err != nil {
			return
		}
		got := "Got a session for " + w.Entry + "."
		if l != nil {
			l.Println("✓ " + got)
			if !v.steps {
				l.Close()
				v.mu.Lock()
				v.live = nil
				v.mu.Unlock()
			}
			return
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		_, _ = fmt.Fprintln(v.w, got)
		return
	}
	v.waited = true
	wait := w
	v.waiting = &wait
	if v.live == nil && !v.plain {
		v.live = v.c.Live()
	}
	l := v.live
	v.mu.Unlock()
	if l != nil {
		l.Set(v.render)
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	_, _ = fmt.Fprintf(v.w, "%s (until %s)\n", waitMessage(w), w.Until.Local().Format(time.TimeOnly))
}

// waitMessage says what a request to the agent waits for.
func waitMessage(w ops.Wait) string {
	if w.For == ops.WaitUnlock {
		return "Waiting for the agent to be unlocked: siphon agent unlock"
	}
	return "Waiting for your yes to the password of " + w.Entry + ", in the agent's dialog or terminal"
}

// render is the live line.
func (v *view) render() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.rt.Clock().Now()
	if v.waiting != nil {
		return waitMessage(*v.waiting) + " · " + countdown(v.waiting.Until.Sub(now)) + " left"
	}
	if v.started.IsZero() {
		return v.preparing + " " + since(now, v.begin)
	}
	bytes := v.doneBytes
	for _, e := range v.running {
		bytes += e.Bytes
	}
	parts := []string{
		fmt.Sprintf("%s %d/%d steps", bar(v.finished, v.total, 20), v.finished, v.total),
		sizeOf(bytes),
	}
	if secs := now.Sub(v.started).Seconds(); secs >= 1 {
		parts = append(parts, sizeOf(int64(float64(bytes)/secs))+"/s")
	}
	parts = append(parts, since(now, v.started))
	if len(v.order) > 0 {
		var names []string
		for _, s := range v.order[:min(2, len(v.order))] {
			e := v.running[s]
			names = append(names, string(e.Phase)+" "+label(e))
		}
		if more := len(v.order) - len(names); more > 0 {
			names = append(names, fmt.Sprintf("+%d more", more))
		}
		parts = append(parts, strings.Join(names, ", "))
	}
	return strings.Join(parts, " · ")
}

// Close ends the live line, so what follows starts on a clean line.
func (v *view) Close() {
	v.mu.Lock()
	l := v.live
	v.live = nil
	v.mu.Unlock()
	l.Close()
}

// stepLine describes a step that finished.
func stepLine(e engine.Event) string {
	width := len(strconv.Itoa(e.Total))
	line := fmt.Sprintf("[%*d/%d] %-8s %-8s %s", width, e.Finished, e.Total, e.Phase, e.Status, label(e))
	if e.Status == engine.StatusDone {
		return line + fmt.Sprintf("  %s  %s", sizeOf(e.Bytes), e.Elapsed.Round(time.Millisecond))
	}
	if e.Err != nil {
		line += "  " + ops.OneLine(e.Err.Error())
	}
	return line
}

// label names what a step covers: its table, with the chunk when it is one
// of several, or the kind of object.
func label(e engine.Event) string {
	return ops.Covers{Kind: e.Covers.Kind, Table: e.Covers.Table}.Label(e.Chunk)
}

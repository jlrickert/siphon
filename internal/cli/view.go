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
	"github.com/jlrickert/siphon/internal/ops"
)

// view shows on standard error how a run goes: a line for each finished step,
// and at a terminal a live line under them, which says what is being prepared
// and then has a bar of steps, the bytes moved and the steps running. With
// --json there is no live line.
type view struct {
	rt   *toolkit.Runtime
	w    io.Writer
	live *live

	mu    sync.Mutex
	begin time.Time
	run   progress
}

// progress is where a plan stands: that of the run, or of the recovery backup a
// transfer takes before its own.
type progress struct {
	started         time.Time
	recovery        bool
	total, finished int
	bytes           int64
	// running are the events of the steps running, in the order they started.
	running []engine.Event
}

func (a *App) newView() *view {
	v := &view{rt: a.rt, w: a.console.err(), begin: a.rt.Clock().Now()}
	if !a.asJSON {
		if v.live = newLive(a.rt, v.w); v.live != nil {
			v.live.set(v.render)
		}
	}
	return v
}

// onEvent takes a step's event.
func (v *view) onEvent(e engine.Event) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.run.started.IsZero() || v.run.recovery != e.Recovery {
		v.run = progress{started: v.rt.Clock().Now(), recovery: e.Recovery}
	}
	v.run.add(e)
	if e.Kind != engine.EventFinished {
		return
	}
	if v.live != nil {
		v.live.println(stepLine(e))
		return
	}
	_, _ = fmt.Fprintln(v.w, stepLine(e))
}

func (p *progress) add(e engine.Event) {
	p.total, p.finished = e.Total, e.Finished
	at := -1
	for i, running := range p.running {
		if running.Step == e.Step {
			at = i
		}
	}
	switch {
	case e.Kind == engine.EventFinished:
		p.bytes += e.Bytes
		if at >= 0 {
			p.running = append(p.running[:at], p.running[at+1:]...)
		}
	case at >= 0:
		p.running[at] = e
	default:
		p.running = append(p.running, e)
	}
}

// render is the live line.
func (v *view) render() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.rt.Clock().Now()
	if v.run.started.IsZero() {
		return "Connecting and planning… " + since(now, v.begin)
	}
	return v.run.render(now)
}

func (p *progress) render(now time.Time) string {
	bytes := p.bytes
	for _, e := range p.running {
		bytes += e.Bytes
	}
	steps := fmt.Sprintf("%s %d/%d steps", bar(p.finished, p.total, 20), p.finished, p.total)
	if p.recovery {
		steps = "backing up first " + steps
	}
	parts := []string{steps, sizeOf(bytes)}
	if secs := now.Sub(p.started).Seconds(); secs >= 1 {
		parts = append(parts, sizeOf(int64(float64(bytes)/secs))+"/s")
	}
	parts = append(parts, since(now, p.started))
	var names []string
	for i, e := range p.running {
		if i == 2 {
			names = append(names, fmt.Sprintf("+%d more", len(p.running)-i))
			break
		}
		names = append(names, string(e.Phase)+" "+ops.CoversOf(e.Covers).Label(e.Chunk))
	}
	if len(names) > 0 {
		parts = append(parts, strings.Join(names, ", "))
	}
	return strings.Join(parts, " · ")
}

// close ends the live line, so what follows starts on a clean line.
func (v *view) close() {
	if v.live != nil {
		v.live.close()
	}
}

// stepLine describes a step that finished.
func stepLine(e engine.Event) string {
	line := fmt.Sprintf("[%*d/%d] ", len(strconv.Itoa(e.Total)), e.Finished, e.Total)
	if e.Recovery {
		line = "backup " + line
	}
	line += fmt.Sprintf("%-9s %-8s %s", e.Phase, e.Status, ops.CoversOf(e.Covers).Label(e.Chunk))
	if e.Status == engine.StatusDone {
		return line + fmt.Sprintf("  %s  %s", sizeOf(e.Bytes), e.Elapsed.Round(time.Millisecond))
	}
	if e.Err != nil {
		line += "  " + ops.OneLine(e.Err.Error())
	}
	return line
}

// since writes how long ago begin was, to a tenth of a second.
func since(now, begin time.Time) string {
	return now.Sub(begin).Round(100 * time.Millisecond).String()
}

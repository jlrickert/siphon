package mcp

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/ops"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// progress sends a call's steps and waits to its client as progress
// notifications. Progress counts the plan's finished steps against its
// total, and rises a little with every other notification, never to the
// next whole step: MCP asks that it rise with each one.
type progress struct {
	token any
	// send sends a notification; a client that has gone away is no reason
	// to stop the work, so it reports nothing.
	send func(*sdk.ProgressNotificationParams)

	mu       sync.Mutex
	finished int     // the most steps seen finished
	between  int     // notifications since finished last rose
	total    int     // the plan's steps, once known
	last     float64 // the progress last sent
	sent     bool
}

// newProgress returns the reporter of a call that asked for progress, or
// nil.
func newProgress(ctx context.Context, req *sdk.CallToolRequest) *progress {
	if req == nil || req.Params == nil || req.Session == nil {
		return nil
	}
	token := req.Params.GetProgressToken()
	if token == nil {
		return nil
	}
	session := req.Session
	return &progress{token: token, send: func(p *sdk.ProgressNotificationParams) { _ = session.NotifyProgress(ctx, p) }}
}

// event reports a step's event.
func (p *progress) event(e engine.Event) {
	p.notify(e.Finished, e.Total, eventMessage(e))
}

// wait reports a wait for the agent.
func (p *progress) wait(w ops.Wait) {
	p.notify(-1, 0, waitMessage(w))
}

// notify sends one notification. finished is the steps finished, or -1
// when the message is not about a step.
func (p *progress) notify(finished, total int, message string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if total > 0 {
		p.total = total
	}
	if finished > p.finished {
		p.finished, p.between = finished, 0
	} else {
		p.between++
	}
	// Between two whole steps: 0.5, 0.67, 0.75, ... of the way, never all.
	value := float64(p.finished) + 1 - 1/float64(p.between+1)
	if p.sent && value <= p.last {
		return
	}
	p.last, p.sent = value, true
	params := &sdk.ProgressNotificationParams{ProgressToken: p.token, Progress: value, Message: message}
	if p.total > 0 {
		params.Total = float64(p.total)
	}
	p.send(params)
}

// eventMessage says what a step's event is, as one line.
func eventMessage(e engine.Event) string {
	step := string(e.Phase)
	if label := (ops.Covers{Kind: e.Covers.Kind, Table: e.Covers.Table}).Label(e.Chunk); label != step {
		step += " " + label
	}
	count := ""
	if e.Total > 0 {
		count = fmt.Sprintf(" (%d of %d)", e.Finished, e.Total)
	}
	switch e.Kind {
	case engine.EventStarted:
		return step + ": started"
	case engine.EventProgress:
		return step + ": " + size(e.Bytes)
	case engine.EventFinished:
		switch e.Status {
		case engine.StatusFailed:
			msg := step + ": failed" + count
			if e.Err != nil {
				msg += ": " + ops.OneLine(e.Err.Error())
			}
			return msg
		case engine.StatusSkipped:
			return step + ": skipped" + count
		}
		return fmt.Sprintf("%s: done, %s in %s%s", step, size(e.Bytes), e.Elapsed.Round(time.Millisecond), count)
	}
	return step
}

// waitMessage says what a request to the agent waits for.
func waitMessage(w ops.Wait) string {
	until := ""
	if !w.Until.IsZero() {
		until = ", until " + w.Until.Format(time.TimeOnly)
	}
	switch w.For {
	case ops.WaitUnlock:
		return fmt.Sprintf("waiting for the agent to be unlocked (siphon agent unlock) to log in with %s%s", w.Entry, until)
	case ops.WaitApproval:
		return fmt.Sprintf("waiting for a person to approve the use of %s in the agent%s", w.Entry, until)
	case ops.WaitDone:
		if w.Err != nil {
			return fmt.Sprintf("the agent did not log in with %s: %s", w.Entry, ops.OneLine(w.Err.Error()))
		}
		return fmt.Sprintf("the agent logged in with %s", w.Entry)
	}
	return fmt.Sprintf("waiting for the agent (%s)", w.Entry)
}

// size writes a number of bytes as a person reads it.
func size(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, suffix := float64(n), "kMGTPE"
	i := -1
	for value >= unit && i < len(suffix)-1 {
		value /= unit
		i++
	}
	return fmt.Sprintf("%.1f %cB", value, suffix[i])
}

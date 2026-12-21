package agent

import (
	"log/slog"
	"sync"
	"time"
)

// Outcome is what became of a request.
type Outcome string

// The outcomes of a request.
const (
	// OutcomeAllowed: the entry needs no yes, and a session was served.
	OutcomeAllowed Outcome = "allowed"
	// OutcomeApproved: a person said yes, and a session was served.
	OutcomeApproved Outcome = "approved"
	// OutcomeRemembered: a yes given since the last unlock was used.
	OutcomeRemembered Outcome = "remembered"
	// OutcomeRefused: a person said no, or the request was not for the
	// entry's address.
	OutcomeRefused Outcome = "refused"
	// OutcomeNotAnswered: nobody unlocked the agent or answered in time.
	OutcomeNotAnswered Outcome = "not answered"
	// OutcomeGone: the caller went away before it was answered.
	OutcomeGone Outcome = "gone"
	// OutcomeFailed: anything else.
	OutcomeFailed Outcome = "failed"
)

// Record is one line of the audit log: a request and what became of it, or
// a session's end. It never holds a password.
type Record struct {
	At    time.Time `json:"at"`
	ID    string    `json:"id"`
	Event string    `json:"event"`
	Entry string    `json:"entry"`
	// Bound is the address the entry is bound to, as a person reads it.
	Bound    string  `json:"bound,omitempty"`
	Database string  `json:"database,omitempty"`
	Caller   Caller  `json:"caller"`
	Purpose  string  `json:"purpose,omitempty"`
	Outcome  Outcome `json:"outcome,omitempty"`
	// Reason says why, for an outcome that is not a session.
	Reason string `json:"reason,omitempty"`
}

// The events of the audit log.
const (
	eventRequest      = "request"
	eventOutcome      = "outcome"
	eventSessionEnded = "session ended"
	eventLoginFailed  = "login failed"
	eventUnlocked     = "unlocked"
	eventLocked       = "locked"
)

// recentOutcomes is how many outcomes the agent keeps for its status.
const recentOutcomes = 20

// audit logs every request and its outcome, and keeps the last outcomes.
type audit struct {
	log *slog.Logger

	mu     sync.Mutex
	recent []Record
}

func (a *audit) write(r Record) {
	attrs := []any{
		slog.String("id", r.ID),
		slog.String("entry", r.Entry),
	}
	add := func(key, value string) {
		if value != "" {
			attrs = append(attrs, slog.String(key, value))
		}
	}
	add("bound", r.Bound)
	add("database", r.Database)
	if r.Caller.PID != 0 {
		attrs = append(attrs, slog.Int("pid", r.Caller.PID))
	}
	add("command", r.Caller.Command)
	add("parent", r.Caller.Parent)
	add("purpose", r.Purpose)
	add("outcome", string(r.Outcome))
	add("reason", r.Reason)
	a.log.Info("agent: "+r.Event, attrs...)

	if r.Event != eventOutcome {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recent = append(a.recent, r)
	if len(a.recent) > recentOutcomes {
		a.recent = a.recent[len(a.recent)-recentOutcomes:]
	}
}

// last returns the last outcomes, newest first.
func (a *audit) last() []Record {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Record, len(a.recent))
	for i, r := range a.recent {
		out[len(out)-1-i] = r
	}
	return out
}

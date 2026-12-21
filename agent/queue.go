package agent

import (
	"crypto/rand"
	"encoding/hex"
	"sort"
	"sync"
	"time"
)

// WaitingFor is what a request waits for.
type WaitingFor string

const (
	// WaitingUnlock: the agent is locked, and the request waits for it to
	// be unlocked.
	WaitingUnlock WaitingFor = "locked"
	// WaitingApproval: the request waits for a person's yes.
	WaitingApproval WaitingFor = "asking"
)

// State is where a request stands while it waits, as its caller is told
// each time it starts to wait.
type State struct {
	For WaitingFor `json:"state"`
	// Until is when the request gives up: no answer is a no.
	Until time.Time `json:"until"`
}

// Pending is a request the agent has not yet answered. It holds no
// password.
type Pending struct {
	ID       string     `json:"id"`
	Entry    string     `json:"entry"`
	Database string     `json:"database,omitempty"`
	Caller   Caller     `json:"caller"`
	Purpose  string     `json:"purpose,omitempty"`
	Since    time.Time  `json:"since"`
	Until    time.Time  `json:"until"`
	State    WaitingFor `json:"state"`
}

// queue is the requests waiting.
type queue struct {
	mu    sync.Mutex
	items map[string]*Pending
}

func newQueue() *queue { return &queue{items: map[string]*Pending{}} }

func (q *queue) add(p Pending) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items[p.ID] = &p
}

func (q *queue) set(id string, state WaitingFor) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if p, ok := q.items[id]; ok {
		p.State = state
	}
}

func (q *queue) remove(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.items, id)
}

// list returns the requests waiting, oldest first.
func (q *queue) list() []Pending {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Pending, 0, len(q.items))
	for _, p := range q.items {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Since.Equal(out[j].Since) {
			return out[i].Since.Before(out[j].Since)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// newID is a random identifier for requests and sessions.
func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // crypto/rand does not fail
	return hex.EncodeToString(b)
}

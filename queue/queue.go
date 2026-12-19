// Package queue implements per-agent wake-up queues (R3.5, D5). Queues
// carry wake-up signals ONLY — never event content. Coalescing multiple
// signals into one wake is an optimization that loses no durable content:
// events live in the filesystem store (R3.2–R3.4), and recovery comes from
// durable events plus persisted cursors (R3.3, R3.12).
package queue

import (
	"errors"
	"sync"
)

// Reason explains why an agent was woken. It is signal metadata, not event
// content (R3.5).
type Reason string

const (
	ReasonEvent        Reason = "EVENT"         // an event was committed (R3.5, D1)
	ReasonReconcile    Reason = "RECONCILE"     // startup reconciliation found unread events (R3.12)
	ReasonSessionStart Reason = "SESSION_START" // session opening: autonomous initiation (R2.4)
	ReasonSelf         Reason = "SELF"          // agent self-wake: consecutive cycle (R2.4) or retry backoff
)

// WakeSignal is a content-free wake-up signal (R3.5). On wake, the agent
// reads all relevant durable events after its persisted cursor and decides
// on the freshest authorized state.
type WakeSignal struct {
	AgentID string
	Reason  Reason
}

// ErrClosed is returned by pending Pops when the queue is closed.
var ErrClosed = errors.New("queue: closed")

// AgentQueue is the per-agent wake-up channel view.
type AgentQueue interface {
	// Ch returns the receive-only signal channel (capacity 1: coalescing).
	Ch() <-chan WakeSignal
	// Pending reports whether a signal is pending.
	Pending() bool
}

// Queue is the per-agent wake-up dispatcher.
type Queue interface {
	// Mark sets the agent's dirty flag. It returns false if a signal was
	// already pending (coalesced, R3.5/D5). It never blocks. Coalescing
	// never deletes or loses durable event content.
	Mark(s WakeSignal) bool

	// Agent returns the per-agent queue view (created lazily).
	Agent(agentID string) AgentQueue

	// Depth returns the number of pending signals for an agent (0 or 1).
	Depth(agentID string) int

	// Close closes all per-agent queues; pending receivers observe closure.
	Close() error
}

type memQueue struct {
	mu     sync.Mutex
	chans  map[string]chan WakeSignal
	closed bool
}

type agentQueue struct {
	ch chan WakeSignal
}

func (a agentQueue) Ch() <-chan WakeSignal { return a.ch }

func (a agentQueue) Pending() bool {
	select {
	case <-a.ch:
		return true
	default:
		return false
	}
}

// New returns an in-memory wake-up queue. Channel capacity is 1 per agent:
// structural debounce via coalescing (D5), not timer-based.
func New() Queue {
	return &memQueue{chans: map[string]chan WakeSignal{}}
}

func (q *memQueue) Mark(s WakeSignal) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	ch, ok := q.chans[s.AgentID]
	if !ok {
		ch = make(chan WakeSignal, 1)
		q.chans[s.AgentID] = ch
	}
	select {
	case ch <- s:
		return true
	default:
		return false // coalesced: a signal is already pending (R3.5)
	}
}

func (q *memQueue) Agent(agentID string) AgentQueue {
	q.mu.Lock()
	defer q.mu.Unlock()
	ch, ok := q.chans[agentID]
	if !ok {
		ch = make(chan WakeSignal, 1)
		q.chans[agentID] = ch
	}
	return agentQueue{ch: ch}
}

func (q *memQueue) Depth(agentID string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	ch, ok := q.chans[agentID]
	if !ok {
		return 0
	}
	if len(ch) > 0 {
		return 1
	}
	return 0
}

func (q *memQueue) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return nil
	}
	q.closed = true
	for _, ch := range q.chans {
		close(ch)
	}
	return nil
}

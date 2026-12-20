package agents_test

// The fallback wait wakes the agent on a delay, not at once: a
// consecutive-failure backoff that doubles per fallback. A real event
// still wakes the agent at once, and the session still ends when every
// agent is in fallback.

import (
	"context"
	"sync"
	"testing"
	"time"

	"corridor/llm"
	"corridor/types"
)

// timedBackend records the arrival time of every Complete call.
type timedBackend struct {
	inner llm.Backend
	mu    sync.Mutex
	times []time.Time
}

func (b *timedBackend) Complete(ctx context.Context, system, user string) (*llm.Result, error) {
	b.mu.Lock()
	b.times = append(b.times, time.Now())
	b.mu.Unlock()
	return b.inner.Complete(ctx, system, user)
}

func (b *timedBackend) Capabilities() llm.Capabilities { return b.inner.Capabilities() }
func (b *timedBackend) Config() llm.Config             { return b.inner.Config() }

func (b *timedBackend) callTime(n int) (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 1 || n > len(b.times) {
		return time.Time{}, false
	}
	return b.times[n-1], true
}

// An agent in fallback is not called again before the delayed wake: the
// gap between the last invalid answer of the failed cycle and the first
// call of the next cycle is at least the configured backoff.
func TestFallbackWakeDelayed(t *testing.T) {
	dir := t.TempDir()
	inner := &goalTestBackend{decide: func(calls int, user string) string {
		if calls <= 2 { // two attempts: invalid, repair invalid -> fallback
			return "not even an action"
		}
		return sayAction("back after the delayed wake")
	}}
	ada := &timedBackend{inner: inner}
	bo := waitForeverBackend()
	r := newRunner(t, dir, testRunnerOpts{
		agents:       []string{"Ada", "Bo"},
		backends:     map[string]llm.Backend{"Ada": ada, "Bo": bo},
		maxRepair:    1,
		retryBackoff: 300 * time.Millisecond,
	})
	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(context.Background()) }()
	waitFor(t, 15*time.Second, "recovery message", func() bool { return inner.CallCount() >= 3 })
	r.RequestShutdown()
	<-runDone
	last, ok1 := ada.callTime(2)
	next, ok2 := ada.callTime(3)
	if !ok1 || !ok2 {
		t.Fatalf("backend calls recorded: %d", inner.CallCount())
	}
	if gap := next.Sub(last); gap < 250*time.Millisecond {
		t.Fatalf("gap between the fallback and the next call = %v, want >= the 300ms backoff", gap)
	}
}

// A real event wakes the agent at once: the long fallback delay is cut
// short by the message.
func TestEventWakesFallbackAgentAtOnce(t *testing.T) {
	dir := t.TempDir()
	ada := &goalTestBackend{decide: func(calls int, user string) string {
		if calls <= 2 {
			return "not even an action"
		}
		return sayAction("woken by the event, not the delay")
	}}
	bo := &goalTestBackend{decide: func(calls int, user string) string {
		if calls == 1 {
			return sayAction("wake her up")
		}
		return waitAction(60000)
	}}
	r := newRunner(t, dir, testRunnerOpts{
		agents:       []string{"Ada", "Bo"},
		backends:     map[string]llm.Backend{"Ada": ada, "Bo": bo},
		maxRepair:    1,
		retryBackoff: 30 * time.Second, // the event must cut this short
	})
	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(context.Background()) }()
	start := time.Now()
	waitFor(t, 5*time.Second, "event-woken recovery", func() bool {
		public, _ := r.Hub().Observer().AllPublicEvents(context.Background())
		for _, ev := range public {
			if ev.EventType == types.EventMessage && ev.Actor == "Ada" {
				return true
			}
		}
		return false
	})
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("the fallback wake took %v; the event should have woken Ada at once", el)
	}
	r.RequestShutdown()
	<-runDone
}

// When every agent is in fallback the session still ends: each agent
// wakes after its delay and reaches the failure bound.
func TestAllAgentsInFallbackSessionEnds(t *testing.T) {
	dir := t.TempDir()
	mk := func() *goalTestBackend {
		return &goalTestBackend{decide: func(calls int, user string) string {
			return "not even an action"
		}}
	}
	r := newRunner(t, dir, testRunnerOpts{
		agents:       []string{"Ada", "Bo"},
		backends:     map[string]llm.Backend{"Ada": mk(), "Bo": mk()},
		maxRepair:    1,
		maxFailures:  2,
		retryBackoff: 10 * time.Millisecond,
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, name := range []string{"Ada", "Bo"} {
		if st := r.Hub().AgentStates()[name]; st != types.AgentFailed {
			t.Fatalf("%s state = %s, want FAILED", name, st)
		}
	}
	if st, _ := r.Hub().SessionStatus(); st != types.SessionCompleted {
		t.Fatalf("session = %s, want COMPLETED", st)
	}
}

// An agent that recovers on the delayed wake stays alive: one fallback
// is not a failure bound.
func TestFallbackRecoveryKeepsAgentAlive(t *testing.T) {
	dir := t.TempDir()
	ada := &goalTestBackend{decide: func(calls int, user string) string {
		if calls <= 2 {
			return "not even an action"
		}
		return sayAction("recovered on the delayed wake")
	}}
	bo := &goalTestBackend{decide: func(calls int, user string) string {
		return stopAction()
	}}
	r := newRunner(t, dir, testRunnerOpts{
		agents:       []string{"Ada", "Bo"},
		backends:     map[string]llm.Backend{"Ada": ada, "Bo": bo},
		maxRepair:    1,
		retryBackoff: 100 * time.Millisecond,
	})
	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(context.Background()) }()
	waitFor(t, 15*time.Second, "recovery message", func() bool {
		public, _ := r.Hub().Observer().AllPublicEvents(context.Background())
		for _, ev := range public {
			if ev.EventType == types.EventMessage && ev.Actor == "Ada" {
				return true
			}
		}
		return false
	})
	if st := r.Hub().AgentStates()["Ada"]; st != types.AgentActive {
		t.Fatalf("Ada state after recovery = %s, want ACTIVE", st)
	}
	r.RequestShutdown()
	<-runDone
}

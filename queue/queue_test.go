package queue_test

import (
	"testing"
	"time"

	"corridor/queue"
)

func TestCoalescingKeepsOnePendingSignal(t *testing.T) {
	q := queue.New()
	if !q.Mark(queue.WakeSignal{AgentID: "Ada", Reason: queue.ReasonEvent}) {
		t.Fatal("first Mark should report a new pending signal")
	}
	if q.Mark(queue.WakeSignal{AgentID: "Ada", Reason: queue.ReasonEvent}) {
		t.Fatal("second Mark should coalesce (return false)")
	}
	if q.Depth("Ada") != 1 {
		t.Fatalf("Depth = %d, want 1 (coalesced)", q.Depth("Ada"))
	}
	aq := q.Agent("Ada")
	select {
	case sig := <-aq.Ch():
		if sig.AgentID != "Ada" {
			t.Fatalf("signal agent = %q", sig.AgentID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for wake signal")
	}
	if q.Depth("Ada") != 0 {
		t.Fatalf("Depth after Pop = %d, want 0", q.Depth("Ada"))
	}
	// After consumption, a new signal is accepted again.
	if !q.Mark(queue.WakeSignal{AgentID: "Ada", Reason: queue.ReasonReconcile}) {
		t.Fatal("Mark after consumption should succeed")
	}
}

func TestCoalescingDoesNotBlock(t *testing.T) {
	q := queue.New()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 1000; i++ {
			q.Mark(queue.WakeSignal{AgentID: "Bo", Reason: queue.ReasonEvent})
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Mark blocked — coalescing must never block (R3.5)")
	}
	if q.Depth("Bo") > 1 {
		t.Fatalf("Depth = %d, want at most 1", q.Depth("Bo"))
	}
}

func TestCloseWakesPendingReceivers(t *testing.T) {
	q := queue.New()
	q.Mark(queue.WakeSignal{AgentID: "Ada", Reason: queue.ReasonEvent})
	if err := q.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	aq := q.Agent("Ada")
	// A closed buffered channel delivers its buffered element first, then
	// reports closure.
	sig, ok := <-aq.Ch()
	if !ok || sig.AgentID != "Ada" {
		t.Fatalf("expected the pending buffered signal, got ok=%v sig=%+v", ok, sig)
	}
	if _, ok := <-aq.Ch(); ok {
		t.Fatal("expected closed channel after draining")
	}
	if q.Mark(queue.WakeSignal{AgentID: "Cy", Reason: queue.ReasonEvent}) {
		t.Fatal("Mark after Close should return false")
	}
}

func TestPerAgentIsolation(t *testing.T) {
	q := queue.New()
	q.Mark(queue.WakeSignal{AgentID: "Ada", Reason: queue.ReasonEvent})
	if q.Depth("Bo") != 0 {
		t.Fatal("signal leaked to another agent")
	}
	if q.Depth("Ada") != 1 {
		t.Fatal("signal missing for Ada")
	}
}

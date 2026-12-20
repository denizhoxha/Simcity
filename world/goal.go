package world

// Goal-based session ending (local-docs/goal_based_ending_spec.md,
// amendments A-09/A-10): the world evaluates the session goal after each
// committed state-relevant event, INSIDE the serialized mutation path
// (R3.11), so evaluation depends only on committed state events and a
// replay reaches the goal at the same sequence. The durable goal events
// (goal_reached / goal_holding / goal_lost) carry deterministic event
// IDs (R3.6), so a repeated evaluation after a crash is idempotent.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"

	"corridor/queue"
	"corridor/types"
)

// goalState fields live on the Hub (see world.go): goalReached,
// goalAnchorSeq, goalHoldingSince, goalHoldCommits, goalClosing,
// goalEndReason, goalBestEndorsers, goalReachedCh.

// GoalProgress is the read-only view of the goal's current position:
// the current value, who endorsed it, and what is needed. It is what
// the runner observes and what the visible prompt section renders.
type GoalProgress struct {
	Configured bool
	Key        string
	Value      json.RawMessage // current value of the goal key (nil = unset)
	Allowed    bool            // the current value satisfies the condition
	Endorsers  []string        // agents whose current endorsement equals the value
	Needed     int
	Held       bool // the condition holds right now
	Holding    bool // held and waiting out hold_events
	Reached    bool // goal_reached committed; the session will end
	EndReason  string
}

// GoalReachedChan returns the channel on which the hub reports a reached
// goal (buffered, non-blocking send; the runner may also poll
// GoalProgress). The channel is never closed while the hub lives.
func (h *Hub) GoalReachedChan() <-chan GoalProgress { return h.goalReachedCh }

// GoalProgress returns the current goal position (R2.6 observable world).
func (h *Hub) GoalProgress() GoalProgress {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.goalProgressLocked()
}

func (h *Hub) goalProgressLocked() GoalProgress {
	g := h.cfg.Goal
	if g == nil {
		return GoalProgress{}
	}
	p := GoalProgress{Configured: true, Key: g.Key, Needed: g.Endorsements, Reached: h.goalReached, Holding: h.goalHoldingSince != 0, EndReason: h.goalEndReason}
	entry, ok := h.state[g.Key]
	if ok {
		p.Value = entry.Value
		p.Allowed = g.Allows(entry.Value)
		held, _, endorsers := h.goalAssessLocked()
		p.Held = held
		p.Endorsers = endorsers
		if !p.Allowed {
			// The value exists but is not an allowed one: report who
			// endorsed (nothing matches a disallowed value by definition).
			p.Endorsers = nil
		}
	}
	return p
}

// goalAssessLocked evaluates the goal condition against the committed
// state snapshot. Returns whether the condition holds, the current value
// and the agents whose endorsement equals the current value. FAILED
// agents' endorsements still count (they were given while the agent was
// able to act). Caller must hold h.mu.
func (h *Hub) goalAssessLocked() (bool, json.RawMessage, []string) {
	g := h.cfg.Goal
	entry, ok := h.state[g.Key]
	if !ok {
		return false, nil, nil
	}
	value := entry.Value
	if !g.Allows(value) {
		return false, value, nil
	}
	var endorsers []string
	for _, a := range h.cfg.Agents {
		e, ok := h.state[types.EndorsementKey(g.Key, a)]
		if !ok || !canonicalValueEqual(e.Value, value) {
			continue
		}
		endorsers = append(endorsers, a)
	}
	if g.Endorsements <= 1 {
		// The simple form: the write of the value itself satisfies the
		// goal without any endorsement key (endorsements: 1).
		if len(endorsers) == 0 {
			endorsers = []string{entry.Writer}
		}
		return true, value, endorsers
	}
	return len(endorsers) >= g.Endorsements, value, endorsers
}

// goalAnchorLocked returns the state-stream sequence that anchors the
// current hold: the highest state seq among the goal key and the
// endorsing writes. It makes the goal event IDs deterministic — the same
// durable events always produce the same anchor, so a repeated
// evaluation after a crash reuses the same event identity (R3.6).
func (h *Hub) goalAnchorLocked(endorsers []string) int64 {
	anchor := int64(0)
	if e, ok := h.state[h.cfg.Goal.Key]; ok && e.Seq > anchor {
		anchor = e.Seq
	}
	for _, a := range endorsers {
		if e, ok := h.state[types.EndorsementKey(h.cfg.Goal.Key, a)]; ok && e.Seq > anchor {
			anchor = e.Seq
		}
	}
	return anchor
}

// evaluateGoalLocked runs after each committed public or state event,
// inside the serialized path (R3.11). ev is nil for the resume
// evaluation, which treats a pending hold as passed. Caller must hold
// h.mu.
func (h *Hub) evaluateGoalLocked(ctx context.Context, ev *types.Event) {
	g := h.cfg.Goal
	if g == nil || h.goalReached || h.sessionDone {
		return
	}
	if ev != nil && ev.StreamID != types.StreamPublic && ev.StreamID != types.StreamState {
		return // only public and state events drive evaluation and the hold
	}
	held, value, endorsers := h.goalAssessLocked()
	if len(endorsers) > h.goalBestEndorsers {
		h.goalBestEndorsers = len(endorsers)
		h.metrics.recordGoalBest(len(endorsers))
	}
	if !held {
		if h.goalHoldingSince != 0 {
			// The value flipped during the hold: the near-miss is
			// visible in the transcript and the session continues.
			h.commitGoalEventLocked(ctx, types.EventGoalLost, h.goalAnchorLocked(endorsers), types.GoalEventPayload{
				Key: g.Key, Value: value, Endorsers: endorsers, StateSeq: h.goalAnchorLocked(endorsers),
				Needed: g.Endorsements, HoldEvents: g.HoldEvents,
			})
			h.goalHoldingSince = 0
			h.goalHoldCommits = 0
		}
		return
	}
	anchor := h.goalAnchorLocked(endorsers)
	if ev == nil || g.HoldEvents <= 0 {
		h.commitGoalReachedLocked(ctx, anchor, value, endorsers)
		return
	}
	if h.goalHoldingSince == 0 {
		h.goalHoldingSince = h.commitCounter
		h.goalHoldCommits = 0
		h.commitGoalEventLocked(ctx, types.EventGoalHolding, anchor, types.GoalEventPayload{
			Key: g.Key, Value: value, Endorsers: endorsers, StateSeq: anchor,
			Needed: g.Endorsements, HoldEvents: g.HoldEvents,
		})
		return
	}
	h.goalHoldCommits++
	if h.goalHoldCommits >= g.HoldEvents {
		h.commitGoalReachedLocked(ctx, anchor, value, endorsers)
	}
}

// commitGoalReachedLocked records the durable goal_reached event and
// flips the in-memory ending state. A repeated call is idempotent through
// the deterministic event ID (R3.6/R3.10).
func (h *Hub) commitGoalReachedLocked(ctx context.Context, anchor int64, value json.RawMessage, endorsers []string) {
	g := h.cfg.Goal
	_, existing, err := h.commitGoalEventLocked(ctx, types.EventGoalReached, anchor, types.GoalEventPayload{
		Key: g.Key, Value: value, Endorsers: endorsers, StateSeq: anchor,
		Needed: g.Endorsements, HoldEvents: g.HoldEvents,
	})
	if err != nil {
		// The commit that triggered this already succeeded; the next
		// commit or the restart re-evaluates and repairs (R3.6).
		log.Printf("corridor: goal_reached commit failed: %v", err)
		return
	}
	h.goalReached = true
	canonical, ok := types.CanonicalJSON(value)
	vs := string(value)
	if ok {
		vs = string(canonical)
	}
	h.goalEndReason = fmt.Sprintf("goal: %s = %s endorsed by %d", g.Key, vs, len(endorsers))
	h.metrics.recordGoalReached(anchor, endorsers, h.budgetCalls, h.commitCounter, g.Key, vs)
	if g.ClosingTurns > 0 {
		h.goalClosing = true
	}
	if !existing {
		p := h.goalProgressLocked()
		select {
		case h.goalReachedCh <- p:
		default: // a notification is already pending
		}
	}
}

// commitGoalEventLocked commits one durable goal lifecycle event with the
// deterministic ID evt_<kind>_<anchor>. Caller must hold h.mu.
func (h *Hub) commitGoalEventLocked(ctx context.Context, kind types.EventType, anchor int64, pl types.GoalEventPayload) (types.Event, bool, error) {
	payload, _ := json.Marshal(pl)
	ev := types.Event{
		EventID:   "evt_" + string(kind) + "_" + strconv.FormatInt(anchor, 10),
		StreamID:  types.StreamInterventions,
		EventType: kind,
		Actor:     "system",
		Payload:   payload,
	}
	return h.commitLocked(ctx, ev, queue.ReasonEvent)
}

// canonicalValueEqual compares two JSON values semantically (canonical
// encoding: sorted keys, no insignificant whitespace).
func canonicalValueEqual(a, b json.RawMessage) bool {
	ca, oka := types.CanonicalJSON(a)
	cb, okb := types.CanonicalJSON(b)
	return oka && okb && string(ca) == string(cb)
}

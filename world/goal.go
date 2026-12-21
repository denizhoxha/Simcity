package world

// Goal-based session ending (optional): the world evaluates the session goal after each
// committed state-relevant event, INSIDE the serialized mutation path,
// so evaluation depends only on committed state events and a
// replay reaches the goal at the same sequence. The durable goal events
// (goal_reached / goal_holding / goal_lost) and the goal-key write on
// quorum carry deterministic event IDs, so a repeated evaluation after a
// crash is idempotent.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strconv"

	"corridor/queue"
	"corridor/types"
)

// goalState fields live on the Hub (see world.go): goalReached,
// goalAnchorSeq, goalHoldingSince, goalHoldCommits, goalClosing,
// goalEndReason, goalBestEndorsers, goalReachedCh, goalEnding.

// GoalTally is one allowed value and the agents whose current
// endorsement holds that value. The tally is what the visible prompt
// section renders and what the world judges: with endorsements above 1
// the goal is decided by signatures alone, without the goal key being
// set first.
type GoalTally struct {
	Value     json.RawMessage
	Endorsers []string
}

// GoalProgress is the read-only view of the goal's current position:
// the endorsement tally per value and what is needed. It is what
// the runner observes and what the visible prompt section renders.
type GoalProgress struct {
	Configured bool
	Key        string
	Value      json.RawMessage // current value of the goal key (nil = unset)
	Allowed    bool            // the current value satisfies the condition
	Tally      []GoalTally     // endorsers grouped by value (allowed values only)
	Best       int             // the largest endorsement group
	Endorsers  []string        // endorsers of the current goal-key value (simple form)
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

// GoalProgress returns the current goal position (observable world).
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
	if _, ok := h.state[g.Key]; ok {
		p.Value = h.state[g.Key].Value
		p.Allowed = g.Allows(p.Value)
	}
	held, _, endorsers, tally := h.goalAssessLocked()
	p.Tally = tally
	for _, t := range tally {
		if len(t.Endorsers) > p.Best {
			p.Best = len(t.Endorsers)
		}
	}
	if p.Allowed {
		// The simple form: who stands behind the current goal-key value.
		p.Endorsers = endorsers
	}
	p.Held = held
	return p
}

// goalTallyLocked groups the current endorsements by value: only values
// the goal allows and only non-null endorsements count (a withdrawal is
// not an endorsement). FAILED agents' endorsements still count — they
// were given while the agent was able to act. Groups are ordered by
// their canonical value for determinism. Caller must hold h.mu.
func (h *Hub) goalTallyLocked() []GoalTally {
	g := h.cfg.Goal
	type group struct {
		value     json.RawMessage
		canonical string
		endorsers []string
	}
	var groups []group
	seen := map[string]int{}
	for _, a := range h.participants() {
		e, ok := h.state[types.EndorsementKey(g.Key, a)]
		if !ok || isJSONNull(e.Value) || !g.Allows(e.Value) {
			continue
		}
		c, ok := types.CanonicalJSON(e.Value)
		if !ok {
			continue
		}
		i, exists := seen[string(c)]
		if !exists {
			seen[string(c)] = len(groups)
			groups = append(groups, group{value: c, canonical: string(c)})
			i = seen[string(c)]
		}
		groups[i].endorsers = append(groups[i].endorsers, a)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].canonical < groups[j].canonical })
	out := make([]GoalTally, len(groups))
	for i, gr := range groups {
		out[i] = GoalTally{Value: gr.value, Endorsers: gr.endorsers}
	}
	return out
}

// endorsersOfValueLocked lists the agents whose current endorsement is
// the given value. Caller must hold h.mu.
func (h *Hub) endorsersOfValueLocked(value json.RawMessage) []string {
	var out []string
	for _, a := range h.participants() {
		e, ok := h.state[types.EndorsementKey(h.cfg.Goal.Key, a)]
		if ok && !isJSONNull(e.Value) && canonicalValueEqual(e.Value, value) {
			out = append(out, a)
		}
	}
	return out
}

// goalAssessLocked evaluates the goal condition against the committed
// state snapshot. With endorsements above 1 the goal holds as soon as
// that many agents currently endorse the same allowed value — the goal
// key does not need to be set. With endorsements of 1 the simple form
// holds: the write of an allowed value to the goal key, or one
// endorsement, reaches the goal. The returned value and endorsers are
// the largest endorsement group (nil when there is none), so a
// near-miss stay visible. Caller must hold h.mu.
func (h *Hub) goalAssessLocked() (held bool, value json.RawMessage, endorsers []string, tally []GoalTally) {
	g := h.cfg.Goal
	tally = h.goalTallyLocked()
	for _, t := range tally {
		if value == nil || len(t.Endorsers) > len(endorsers) {
			value, endorsers = t.Value, t.Endorsers
		}
	}
	if g.Endorsements > 1 {
		return len(endorsers) >= g.Endorsements && len(endorsers) > 0, value, endorsers, tally
	}
	// The simple form.
	if entry, ok := h.state[g.Key]; ok && g.Allows(entry.Value) {
		for _, t := range tally {
			if canonicalValueEqual(t.Value, entry.Value) {
				return true, entry.Value, t.Endorsers, tally
			}
		}
		return true, entry.Value, []string{entry.Writer}, tally
	}
	if len(endorsers) > 0 {
		return true, value, endorsers, tally
	}
	return false, nil, nil, tally
}

// goalAnchorLocked returns the state-stream sequence that anchors the
// current hold: the highest state seq among the endorsing writes. It
// makes the goal event IDs deterministic — the same durable events
// always produce the same anchor, so a repeated evaluation after a
// crash reuses the same event identity. With endorsements above 1 the
// goal key is not part of the anchor: the world writes it after the
// anchor is fixed, and a replay must recompute the same anchor even
// when the earlier attempt already committed that write. Caller must
// hold h.mu.
func (h *Hub) goalAnchorLocked(endorsers []string) int64 {
	anchor := int64(0)
	if h.cfg.Goal.Endorsements <= 1 {
		if e, ok := h.state[h.cfg.Goal.Key]; ok && e.Seq > anchor {
			anchor = e.Seq
		}
	}
	for _, a := range endorsers {
		if e, ok := h.state[types.EndorsementKey(h.cfg.Goal.Key, a)]; ok && e.Seq > anchor {
			anchor = e.Seq
		}
	}
	return anchor
}

// evaluateGoalLocked runs after each committed public or state event,
// inside the serialized path. ev is nil for the resume
// evaluation, which treats a pending hold as passed. Caller must hold
// h.mu.
func (h *Hub) evaluateGoalLocked(ctx context.Context, ev *types.Event) {
	g := h.cfg.Goal
	if g == nil || h.goalReached || h.sessionDone || h.goalEnding {
		return
	}
	if ev != nil && ev.StreamID != types.StreamPublic && ev.StreamID != types.StreamState {
		return // only public and state events drive evaluation and the hold
	}
	// An operator intervention that sets the goal key to an allowed
	// value reaches the goal at once: agents decide by signatures, but
	// the operator's direct write is a decision of its own.
	if g.Endorsements > 1 && ev != nil && ev.EventType == types.EventStateChange &&
		ev.StreamID == types.StreamState && ev.Actor != "system" && !h.isParticipant(ev.Actor) {
		var pl types.StateChangePayload
		if err := json.Unmarshal(ev.Payload, &pl); err == nil && pl.Key == g.Key && g.Allows(pl.Value) {
			if entry, ok := h.state[g.Key]; ok {
				h.commitGoalReachedLocked(ctx, entry.Seq, pl.Value, h.endorsersOfValueLocked(pl.Value), true)
			}
			return
		}
	}
	held, value, endorsers, tally := h.goalAssessLocked()
	best := 0
	for _, t := range tally {
		if len(t.Endorsers) > best {
			best = len(t.Endorsers)
		}
	}
	if best > h.goalBestEndorsers {
		h.goalBestEndorsers = best
		h.metrics.recordGoalBest(best)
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
		h.commitGoalReachedLocked(ctx, anchor, value, endorsers, false)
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
		h.commitGoalReachedLocked(ctx, anchor, value, endorsers, false)
	}
}

// commitGoalReachedLocked records the durable goal_reached event and
// flips the in-memory ending state. With endorsements above 1 the world
// writes the goal key itself first (writer "system", deterministic
// event ID) — the goal key is the result, not a precondition. A
// repeated call is idempotent through the deterministic event IDs:
// after a crash between the two commits the resume evaluation
// completes the sequence without duplicates.
func (h *Hub) commitGoalReachedLocked(ctx context.Context, anchor int64, value json.RawMessage, endorsers []string, operator bool) {
	g := h.cfg.Goal
	if h.goalEnding {
		return
	}
	h.goalEnding = true
	defer func() { h.goalEnding = false }()
	if !operator && g.Endorsements > 1 {
		if e, ok := h.state[g.Key]; !ok || !canonicalValueEqual(e.Value, value) {
			if _, _, err := h.commitGoalKeyWriteLocked(ctx, anchor, value); err != nil {
				// The commit that triggered this already succeeded; the
				// next commit or the restart re-evaluates and repairs.
				log.Printf("corridor: goal key write commit failed: %v", err)
				return
			}
		}
	}
	if h.goalFault != nil {
		if err := h.goalFault("before_goal_reached"); err != nil {
			return // simulated crash between the goal-key write and goal_reached
		}
	}
	_, existing, err := h.commitGoalEventLocked(ctx, types.EventGoalReached, anchor, types.GoalEventPayload{
		Key: g.Key, Value: value, Endorsers: endorsers, StateSeq: anchor,
		Needed: g.Endorsements, HoldEvents: g.HoldEvents, Operator: operator,
	})
	if err != nil {
		// The commit that triggered this already succeeded; the next
		// commit or the restart re-evaluates and repairs.
		log.Printf("corridor: goal_reached commit failed: %v", err)
		return
	}
	h.goalReached = true
	vs := string(value)
	if c, ok := types.CanonicalJSON(value); ok {
		vs = string(c)
	}
	if operator {
		h.goalEndReason = fmt.Sprintf("goal: %s = %s set by operator", g.Key, vs)
	} else {
		h.goalEndReason = fmt.Sprintf("goal: %s = %s endorsed by %d", g.Key, vs, len(endorsers))
	}
	h.metrics.recordGoalReached(anchor, endorsers, h.metrics.llmCalls, h.commitCounter)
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

// commitGoalKeyWriteLocked commits the world's own write of the goal key
// on quorum: a state change with writer "system" and the deterministic
// event ID evt_goal_key_<anchor>. Caller must hold h.mu.
func (h *Hub) commitGoalKeyWriteLocked(ctx context.Context, anchor int64, value json.RawMessage) (types.Event, bool, error) {
	payload, _ := json.Marshal(types.StateChangePayload{Key: h.cfg.Goal.Key, Value: value})
	ev := types.Event{
		EventID:   "evt_goal_key_" + strconv.FormatInt(anchor, 10),
		StreamID:  types.StreamState,
		EventType: types.EventStateChange,
		Actor:     "system",
		Payload:   payload,
	}
	return h.commitLocked(ctx, ev, queue.ReasonEvent)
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

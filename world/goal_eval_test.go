package world_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"corridor/types"
	"corridor/world"
)

func writeState(t *testing.T, hub *world.Hub, agent, key, value string) {
	t.Helper()
	if _, err := hub.ApplyChangeState(context.Background(), agent, key, json.RawMessage(value), nil, types.NewActionID()); err != nil {
		t.Fatalf("ApplyChangeState(%s, %s): %v", agent, key, err)
	}
}

func goalEvents(t *testing.T, hub *world.Hub) []types.Event {
	t.Helper()
	evs, err := hub.Observer().AllInterventionEvents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []types.Event
	for _, ev := range evs {
		if types.IsGoalEventType(ev.EventType) {
			out = append(out, ev)
		}
	}
	return out
}

func goalInputOf(cond func(*types.GoalInput), endorse string) *types.GoalInput {
	in := types.GoalInput{Key: "decision", EndorsementsSpec: endorse}
	cond(&in)
	return &in
}

// Simple goal: the write of the value ends the evaluation; a different
// value does not.
func TestGoalSimpleReachedAndNotReached(t *testing.T) {
	in := goalInputOf(func(g *types.GoalInput) { g.Equals = json.RawMessage(`"ratified"`) }, "1")
	hub, _ := bootstrapWithGoal(t, in, "Ada", "Bo")

	writeState(t, hub, "Ada", "decision", `"other"`)
	if p := hub.GoalProgress(); p.Held || p.Reached || p.Allowed {
		t.Fatalf("progress = %+v, want not held", p)
	}
	if len(goalEvents(t, hub)) != 0 {
		t.Fatal("goal events before the goal value")
	}

	writeState(t, hub, "Bo", "decision", `"ratified"`)
	p := hub.GoalProgress()
	if !p.Held || !p.Reached {
		t.Fatalf("progress = %+v, want held+reached", p)
	}
	if p.EndReason != `goal: decision = "ratified" endorsed by 1` {
		t.Fatalf("end reason = %q", p.EndReason)
	}
	if len(p.Endorsers) != 1 || p.Endorsers[0] != "Bo" {
		t.Fatalf("endorsers = %v, want [Bo] (the writer)", p.Endorsers)
	}
	evs := goalEvents(t, hub)
	if len(evs) != 1 || evs[0].EventType != types.EventGoalReached {
		t.Fatalf("goal events = %+v", evs)
	}
	var pl types.GoalEventPayload
	if err := json.Unmarshal(evs[0].Payload, &pl); err != nil {
		t.Fatal(err)
	}
	if pl.Key != "decision" || string(pl.Value) != `"ratified"` || pl.StateSeq <= 0 {
		t.Fatalf("payload = %+v", pl)
	}
}

// Endorsement counting under the one-step rule: a withdrawal, a switch
// to another value and a re-endorsement; only current endorsements of
// the same allowed value count.
func TestGoalEndorsementCounting(t *testing.T) {
	in := goalInputOf(func(g *types.GoalInput) {
		g.OneOf = []json.RawMessage{json.RawMessage(`"province"`), json.RawMessage(`"all-at-once"`)}
	}, "2")
	hub, _ := bootstrapWithGoal(t, in, "Ada", "Bo", "Cy")

	endorse := func(agent, value string) {
		writeState(t, hub, agent, types.EndorsementKey("decision", agent), value)
	}
	endorse("Bo", `"province"`)
	if p := hub.GoalProgress(); p.Held || p.Best != 1 {
		t.Fatalf("after 1 of 2 endorsements: %+v", p)
	}
	// Bo endorses a DIFFERENT allowed value: "province" loses its only
	// endorser; the new value is visible in the tally.
	endorse("Bo", `"all-at-once"`)
	p := hub.GoalProgress()
	if p.Held || p.Best != 1 || len(p.Tally) != 1 || string(p.Tally[0].Value) != `"all-at-once"` {
		t.Fatalf("endorsement for another value counted: %+v", p)
	}
	// Withdrawal: null counts as nothing.
	endorse("Bo", `null`)
	if p := hub.GoalProgress(); p.Held || p.Best != 0 || len(p.Tally) != 0 {
		t.Fatalf("withdrawal still counted: %+v", p)
	}
	// Back to "province", and Cy joins: the quorum of 2 is reached.
	endorse("Bo", `"province"`)
	endorse("Cy", `"province"`)
	p = hub.GoalProgress()
	if !p.Reached {
		t.Fatalf("2 of 2 endorsements did not reach: %+v", p)
	}
	if p.EndReason != `goal: decision = "province" endorsed by 2` {
		t.Fatalf("end reason = %q", p.EndReason)
	}
}

// An agent that writes the goal key directly is treated as endorsing
// that value: the write lands on its own endorsement key, the goal key
// stays unset, no validation retry is spent, and a value the goal does
// not allow is rejected.
func TestGoalKeyWriteCountsAsEndorsement(t *testing.T) {
	in := goalInputOf(func(g *types.GoalInput) {
		g.OneOf = []json.RawMessage{json.RawMessage(`"a"`), json.RawMessage(`"b"`)}
	}, "2")
	hub, _ := bootstrapWithGoal(t, in, "Ada", "Bo", "Cy")

	if err := hub.ValidateAction("Ada", changeStateAction("Ada", "decision", `"a"`)); err != nil {
		t.Fatalf("goal key write rejected: %v", err)
	}
	if _, err := applyDecisionState(t, hub, "Ada", "decision", `"a"`); err != nil {
		t.Fatalf("goal key write apply: %v", err)
	}
	// The applied write shows in the tally; the goal key itself was not
	// changed.
	p := hub.GoalProgress()
	if len(p.Tally) != 1 || string(p.Tally[0].Value) != `"a"` || len(p.Tally[0].Endorsers) != 1 || p.Tally[0].Endorsers[0] != "Ada" {
		t.Fatalf("tally after the redirected write = %+v", p)
	}
	if _, ok := hub.StateSnapshot()["decision"]; ok {
		t.Fatal("the goal key changed from an agent write")
	}
	// The committed event shows the endorsement key that was applied.
	evs, _ := hub.Observer().AllStateEvents(context.Background())
	if len(evs) == 0 {
		t.Fatal("no state event from the redirected write")
	}
	pl, derr := types.DecodeStateChange(evs[len(evs)-1].Payload)
	if derr != nil || pl.Key != types.EndorsementKey("decision", "Ada") {
		t.Fatalf("applied event key = %+v (%v), want the endorsement key", pl, derr)
	}
	if n := hub.Metrics().Snapshot().ValidationRetries; n != 0 {
		t.Fatalf("validation retries = %d, want 0 (the redirect is not a validation failure)", n)
	}
	// A direct write of a value the goal does not allow is rejected,
	// centrally and before any application.
	before := stateEventCount(t, hub)
	err := hub.ValidateAction("Bo", changeStateAction("Bo", "decision", `"nonsense"`))
	if err == nil || !strings.Contains(err.Error(), "goal allows") {
		t.Fatalf("disallowed goal key write accepted: %v", err)
	}
	if _, aerr := applyDecisionState(t, hub, "Bo", "decision", `"nonsense"`); aerr == nil {
		t.Fatal("disallowed goal key write applied")
	}
	if n := stateEventCount(t, hub); n != before {
		t.Fatalf("state events %d -> %d: rejected write was partially applied", before, n)
	}
}

// Hold: with hold_events > 0 the world records goal_holding, a flip
// records goal_lost and the session continues, and the hold passing
// records goal_reached.
func TestGoalHoldAndLost(t *testing.T) {
	in := goalInputOf(func(g *types.GoalInput) {
		g.Equals = json.RawMessage(`"ratified"`)
		g.HoldEvents = 1
	}, "1")
	hub, _ := bootstrapWithGoal(t, in, "Ada", "Bo")

	writeState(t, hub, "Ada", "decision", `"ratified"`)
	evs := goalEvents(t, hub)
	if len(evs) != 1 || evs[0].EventType != types.EventGoalHolding {
		t.Fatalf("events after the first hold = %+v", evs)
	}
	if p := hub.GoalProgress(); !p.Held || !p.Holding || p.Reached {
		t.Fatalf("progress during hold = %+v", p)
	}
	// A flip during the hold loses the goal; the session continues.
	writeState(t, hub, "Bo", "decision", `"contested"`)
	evs = goalEvents(t, hub)
	if len(evs) != 2 || evs[1].EventType != types.EventGoalLost {
		t.Fatalf("events after the flip = %+v", evs)
	}
	if p := hub.GoalProgress(); p.Reached || p.Holding {
		t.Fatalf("progress after goal_lost = %+v", p)
	}
	// Back to the goal value: holding again, then one more committed
	// public or state event passes the hold.
	writeState(t, hub, "Bo", "decision", `"ratified"`)
	if p := hub.GoalProgress(); !p.Holding {
		t.Fatalf("progress after re-hold = %+v", p)
	}
	appendMessage(t, hub, "Ada", "steady")
	if p := hub.GoalProgress(); !p.Reached {
		t.Fatalf("hold did not pass: %+v", p)
	}
	evs = goalEvents(t, hub)
	kinds := make([]string, len(evs))
	for i, ev := range evs {
		kinds[i] = string(ev.EventType)
	}
	if strings.Join(kinds, ",") != "goal_holding,goal_lost,goal_holding,goal_reached" {
		t.Fatalf("goal event sequence = %v", kinds)
	}
	// The two holding events have different anchors (different state
	// seqs) — distinct, deterministic IDs.
	if evs[0].EventID == evs[2].EventID {
		t.Fatal("holding events share an event ID")
	}
}

// Replay: resuming the same events reaches the goal at the same sequence
// and a repeated evaluation writes exactly one goal_reached event.
func TestGoalReplayAndIdempotentEvent(t *testing.T) {
	zero := 0
	in := goalInputOf(func(g *types.GoalInput) { g.Equals = json.RawMessage(`"ratified"`); g.ClosingTurns = &zero }, "1")
	hub, dir := bootstrapWithGoal(t, in, "Ada", "Bo")
	writeState(t, hub, "Ada", "decision", `"ratified"`)
	writeState(t, hub, "Bo", "decision", `"ratified"`) // second write: same value
	if len(goalEvents(t, hub)) != 1 {
		t.Fatal("expected exactly one goal_reached event")
	}
	first := goalEvents(t, hub)[0]

	// Resume: the stored goal holds — the runner-side ending path takes
	// over; no second event is written, the same anchor is reused.
	hub2, err := bootstrapResume(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	p := hub2.GoalProgress()
	if !p.Reached || p.EndReason != hub.GoalProgress().EndReason {
		t.Fatalf("resumed progress = %+v", p)
	}
	if evs := goalEvents(t, hub2); len(evs) != 1 || evs[0].EventID != first.EventID {
		t.Fatalf("resume wrote goal events = %+v", evs)
	}
	// Even a further write after resume evaluates nothing new.
	writeState(t, hub2, "Ada", "decision", `"ratified"`)
	if evs := goalEvents(t, hub2); len(evs) != 1 {
		t.Fatalf("goal events after resume write = %d, want 1", len(evs))
	}
}

// During closing turns change_state is rejected centrally with a clear
// reason — the outcome cannot be undone.
func TestClosingTurnsRejectChangeState(t *testing.T) {
	ctx := context.Background()
	in := goalInputOf(func(g *types.GoalInput) { g.Equals = json.RawMessage(`"ratified"`) }, "1") // closing_turns default 1
	hub, dir := bootstrapWithGoal(t, in, "Ada", "Bo")
	writeState(t, hub, "Ada", "decision", `"ratified"`)
	err := hub.ValidateAction("Bo", changeStateAction("Bo", "decision", `"other"`))
	if err == nil || !strings.Contains(err.Error(), "closing turns") {
		t.Fatalf("change_state during closing turns: %v", err)
	}
	// EVERY change_state is rejected during closing turns — the outcome
	// cannot be undone, whatever the key.
	if _, err := hub.ApplyChangeState(ctx, "Bo", "other", json.RawMessage(`1`), nil, ""); err == nil {
		t.Fatal("unrelated change_state accepted during closing turns")
	}
	// Other actions stay available (a closing turn says a closing line).
	if err := hub.ValidateAction("Bo", types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "done"}); err != nil {
		t.Fatalf("say rejected during closing turns: %v", err)
	}
	// A resumed session keeps the freeze (the stored goal holds).
	hub2, err := bootstrapResume(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := hub2.ValidateAction("Bo", changeStateAction("Bo", "decision", `"other"`)); err == nil {
		t.Fatal("resumed session allows change_state after goal_reached")
	}
}

// The reached-goal notification reaches subscribers through the hub's
// channel, consistent with how the hub already signals.
func TestGoalReachedNotification(t *testing.T) {
	in := goalInputOf(func(g *types.GoalInput) { g.Exists = true }, "1")
	hub, _ := bootstrapWithGoal(t, in, "Ada", "Bo")
	select {
	case p := <-hub.GoalReachedChan():
		t.Fatalf("unexpected notification: %+v", p)
	default:
	}
	writeState(t, hub, "Ada", "decision", `1`)
	select {
	case p := <-hub.GoalReachedChan():
		if !p.Reached || p.Key != "decision" {
			t.Fatalf("notification = %+v", p)
		}
	default:
		t.Fatal("no goal_reached notification")
	}
}

// FAILED agents' endorsements still count: the assessment iterates the
// configured agent list, not live states.
func TestGoalFailedAgentEndorsementCounts(t *testing.T) {
	in := goalInputOf(func(g *types.GoalInput) { g.Equals = json.RawMessage(`"x"`) }, "2")
	hub, _ := bootstrapWithGoal(t, in, "Ada", "Bo")
	if err := hub.TransitionAgent(context.Background(), "Bo", types.AgentFailed, "test"); err != nil {
		t.Fatal(err)
	}
	writeState(t, hub, "Bo", types.EndorsementKey("decision", "Bo"), `"x"`)
	// Ada's direct write of the goal key is applied as her endorsement:
	// with it the quorum of 2 is reached even though Bo is FAILED.
	writeState(t, hub, "Ada", "decision", `"x"`)
	if p := hub.GoalProgress(); !p.Reached {
		t.Fatalf("FAILED agent's endorsement did not count: %+v", p)
	}
}

// The metrics snapshot carries the goal fields when a goal is configured
// and reached, and omits them entirely otherwise.
func TestGoalMetricsSnapshot(t *testing.T) {
	ctx := context.Background()
	in := goalInputOf(func(g *types.GoalInput) { g.Equals = json.RawMessage(`"ratified"`) }, "1")
	hub, _ := bootstrapWithGoal(t, in, "Ada", "Bo")
	hub.RecordLLMUsage(100, 50, 0, 0) // one accounted decision call
	writeState(t, hub, "Ada", "decision", `"ratified"`)
	snap := hub.Metrics().Snapshot()
	if !snap.GoalReached || snap.GoalReachedStateSeq <= 0 {
		t.Fatalf("snapshot goal fields = %+v", snap)
	}
	if len(snap.GoalEndorsers) != 1 || snap.GoalEndorsers[0] != "Ada" {
		t.Fatalf("goal endorsers = %v", snap.GoalEndorsers)
	}
	if snap.LLMCallsAtGoal != 1 || snap.EventsAtGoal <= 0 {
		t.Fatalf("calls/events at goal = %d/%d", snap.LLMCallsAtGoal, snap.EventsAtGoal)
	}
	data, _ := json.Marshal(snap)
	if !strings.Contains(string(data), `"goal_reached":true`) {
		t.Fatal("goal_reached missing from the serialized snapshot")
	}

	// Unmet goal: best endorsements are reported.
	in2 := goalInputOf(func(g *types.GoalInput) { g.Equals = json.RawMessage(`"ratified"`) }, "2")
	hub2, _ := bootstrapWithGoal(t, in2, "Ada", "Bo")
	writeState(t, hub2, "Ada", "decision", `"ratified"`)
	writeState(t, hub2, "Ada", types.EndorsementKey("decision", "Ada"), `"ratified"`)
	snap2 := hub2.Metrics().Snapshot()
	if snap2.GoalReached || snap2.GoalBestEndorsements != 1 {
		t.Fatalf("unmet snapshot = %+v", snap2)
	}

	// No goal: the goal fields are omitted from metrics.json entirely.
	hub3, _ := bootstrap(t, "Ada", "Bo")
	data3, _ := json.Marshal(hub3.Metrics().Snapshot())
	for _, key := range []string{"goal_reached", "goal_endorsers", "llm_calls_at_goal", "events_at_goal", "goal_best_endorsements", "closing_turns"} {
		if strings.Contains(string(data3), `"`+key) {
			t.Fatalf("goal-less metrics carry %q: %s", key, data3)
		}
	}

	// Closing-turn counters are visible.
	hub3.RecordClosingTurnRun()
	hub3.RecordClosingTurnSkipped()
	snap3 := hub3.Metrics().Snapshot()
	if snap3.ClosingTurnsRun != 1 || snap3.ClosingTurnsSkipped != 1 {
		t.Fatalf("closing counters = %+v", snap3)
	}
	_ = ctx
}

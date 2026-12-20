package world_test

// The one-step endorsement rule: the goal is decided by signatures
// alone. With endorsements above 1 the goal holds as soon as that many
// agents currently endorse the same allowed value; the world then
// writes the goal key itself.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"corridor/types"
	"corridor/world"
)

var (
	province  = json.RawMessage(`"province"`)
	allAtOnce = json.RawMessage(`"all-at-once"`)
)

func quorumInput(endorse string) *types.GoalInput {
	return &types.GoalInput{
		Key:              "decision",
		OneOf:            []json.RawMessage{province, allAtOnce},
		EndorsementsSpec: endorse,
	}
}

func endorseState(t *testing.T, hub *world.Hub, agent, value string) {
	t.Helper()
	writeState(t, hub, agent, types.EndorsementKey("decision", agent), value)
}

func stateEventsByKey(t *testing.T, hub *world.Hub, key string) []types.Event {
	t.Helper()
	evs, err := hub.Observer().AllStateEvents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []types.Event
	for _, ev := range evs {
		pl, derr := types.DecodeStateChange(ev.Payload)
		if derr != nil || pl.Key != key {
			continue
		}
		out = append(out, ev)
	}
	return out
}

// Four of seven endorse the same value with the goal key unset: the
// goal is reached, and the world wrote the goal key with writer system.
func TestQuorumEndorsementsWriteGoalKey(t *testing.T) {
	in := quorumInput("4")
	hub, _ := bootstrapWithGoal(t, in, "A1", "A2", "A3", "A4", "A5", "A6", "A7")

	endorseState(t, hub, "A1", `"province"`)
	endorseState(t, hub, "A2", `"province"`)
	endorseState(t, hub, "A3", `"province"`)
	if p := hub.GoalProgress(); p.Held || p.Reached || p.Best != 3 {
		t.Fatalf("3 of 4 endorsements: %+v", p)
	}
	if _, ok := hub.StateSnapshot()["decision"]; ok {
		t.Fatal("the goal key was written before the quorum")
	}
	endorseState(t, hub, "A4", `"province"`)
	p := hub.GoalProgress()
	if !p.Reached {
		t.Fatalf("4 of 4 endorsements did not reach: %+v", p)
	}
	if p.EndReason != `goal: decision = "province" endorsed by 4` {
		t.Fatalf("end reason = %q", p.EndReason)
	}
	view, ok := hub.StateSnapshot()["decision"]
	if !ok || string(view.Value) != `"province"` || view.Writer != "system" {
		t.Fatalf("goal key after quorum = %+v, want province written by system", view)
	}
	// The world's write is a durable state event with a deterministic ID.
	writes := stateEventsByKey(t, hub, "decision")
	if len(writes) != 1 || !strings.HasPrefix(writes[0].EventID, "evt_goal_key_") {
		t.Fatalf("goal key write events = %+v", writes)
	}
	if writes[0].Actor != "system" {
		t.Fatalf("goal key write actor = %q, want system", writes[0].Actor)
	}
}

// Three and three on different values: nothing reaches the quorum.
func TestSplitEndorsementsDoNotReach(t *testing.T) {
	in := quorumInput("4")
	hub, _ := bootstrapWithGoal(t, in, "A1", "A2", "A3", "A4", "A5", "A6", "A7")
	for _, a := range []string{"A1", "A2", "A3"} {
		endorseState(t, hub, a, `"province"`)
	}
	for _, a := range []string{"A4", "A5", "A6"} {
		endorseState(t, hub, a, `"all-at-once"`)
	}
	p := hub.GoalProgress()
	if p.Held || p.Reached {
		t.Fatalf("split endorsements reached the goal: %+v", p)
	}
	if p.Best != 3 || len(p.Tally) != 2 {
		t.Fatalf("tally = %+v, want two groups of 3", p)
	}
}

// An operator intervention that sets the goal key to an allowed value
// reaches the goal at once, and the end reason says it was set by the
// operator. A disallowed value does not.
func TestOperatorInterventionReachesGoal(t *testing.T) {
	ctx := context.Background()
	in := quorumInput("4")
	hub, dir := bootstrapWithGoal(t, in, "A1", "A2", "A3", "A4", "A5", "A6", "A7")
	if _, err := hub.ApplyChangeState(ctx, "operator", "decision", json.RawMessage(`"nonsense"`), nil, "act-op-x"); err != nil {
		t.Fatal(err)
	}
	if p := hub.GoalProgress(); p.Reached {
		t.Fatalf("a disallowed operator value reached the goal: %+v", p)
	}
	if _, err := hub.ApplyChangeState(ctx, "operator", "decision", province, nil, "act-op-1"); err != nil {
		t.Fatal(err)
	}
	p := hub.GoalProgress()
	if !p.Reached {
		t.Fatalf("operator intervention did not reach the goal: %+v", p)
	}
	if p.EndReason != `goal: decision = "province" set by operator` {
		t.Fatalf("end reason = %q", p.EndReason)
	}
	// The replay keeps the operator reason.
	hub2, err := bootstrapResume(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	if p2 := hub2.GoalProgress(); !p2.Reached || p2.EndReason != p.EndReason {
		t.Fatalf("resumed progress = %+v, want %+v", p2, p)
	}
}

// Two values with n = 2 of 7: the first value to reach 2 wins, and a
// replay reaches the goal at the same point.
func TestFirstValueToQuorumWins(t *testing.T) {
	in := quorumInput("2")
	hub, dir := bootstrapWithGoal(t, in, "A1", "A2", "A3", "A4", "A5", "A6", "A7")
	endorseState(t, hub, "A1", `"province"`)
	endorseState(t, hub, "A2", `"all-at-once"`)
	endorseState(t, hub, "A3", `"province"`) // province reaches 2 first
	p := hub.GoalProgress()
	if !p.Reached || p.EndReason != `goal: decision = "province" endorsed by 2` {
		t.Fatalf("progress = %+v, want province endorsed by 2", p)
	}
	hub2, err := bootstrapResume(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	p2 := hub2.GoalProgress()
	if !p2.Reached || p2.EndReason != p.EndReason {
		t.Fatalf("resumed progress = %+v, want %+v", p2, p)
	}
	if len(goalEvents(t, hub2)) != 1 {
		t.Fatalf("resume wrote more goal events: %+v", goalEvents(t, hub2))
	}
}

// A crash between the world's goal-key write and goal_reached: the
// resume completes the sequence without duplicates.
func TestCrashBetweenGoalKeyWriteAndReached(t *testing.T) {
	zero := 0
	in := quorumInput("2")
	in.ClosingTurns = &zero
	hub, dir := bootstrapWithGoal(t, in, "A1", "A2", "A3")
	hub.SetGoalCommitFault(func(point string) error {
		if point == "before_goal_reached" {
			return errors.New("simulated crash")
		}
		return nil
	})
	endorseState(t, hub, "A1", `"province"`)
	endorseState(t, hub, "A2", `"province"`)
	// Durable at the crash point: the endorsements and the world's
	// goal-key write; goal_reached is not committed.
	if _, ok := hub.StateSnapshot()["decision"]; !ok {
		t.Fatal("the goal key write did not commit before the crash")
	}
	if len(goalEvents(t, hub)) != 0 {
		t.Fatalf("goal events at the crash point = %+v, want none", goalEvents(t, hub))
	}
	// Resume: the evaluation completes the sequence once.
	hub2, err := bootstrapResume(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	p := hub2.GoalProgress()
	if !p.Reached || p.EndReason != `goal: decision = "province" endorsed by 2` {
		t.Fatalf("resumed progress = %+v", p)
	}
	evs := goalEvents(t, hub2)
	if len(evs) != 1 || evs[0].EventType != types.EventGoalReached {
		t.Fatalf("goal events after resume = %+v, want exactly one goal_reached", evs)
	}
	if writes := stateEventsByKey(t, hub2, "decision"); len(writes) != 1 {
		t.Fatalf("goal key writes after resume = %d, want 1 (no duplicate)", len(writes))
	}
}

// A hidden goal with endorsements above 1: agents writing the goal key
// still reach it — the mechanics work the same, only the prompt hides
// them.
func TestHiddenGoalGoalKeyWritesReach(t *testing.T) {
	vis := false
	in := quorumInput("2")
	in.Visible = &vis
	hub, _ := bootstrapWithGoal(t, in, "A1", "A2", "A3")
	writeState(t, hub, "A1", "decision", `"province"`)
	writeState(t, hub, "A2", "decision", `"province"`)
	if p := hub.GoalProgress(); !p.Reached || !strings.Contains(p.EndReason, "province") {
		t.Fatalf("hidden goal not reached by goal-key writes: %+v", p)
	}
}

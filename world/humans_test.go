package world_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

const humanRoomsJSON = `{
  "rooms": [
    { "id": "cabinet", "members": ["Ada", "Bo", "Anna Berger"] },
    { "id": "security", "members": ["Cy", "Ada"] }
  ]
}`

func humanOpts(t *testing.T, dir string, rooms bool, goal *types.GoalInput, disclosure string) world.BootstrapOptions {
	t.Helper()
	opts := world.BootstrapOptions{
		DataDir:        dir,
		SessionID:      "human-test",
		Topic:          "human seat",
		Agents:         []string{"Ada", "Bo", "Cy"},
		PrivateChannel: true,
		Humans:         []types.HumanSeat{{Name: "Anna Berger", Role: "Mayor", Disclosure: disclosure, WaitSeconds: 60}},
		Goal:           goal,
	}
	if rooms {
		cfg, err := types.ParseRoomsConfig([]byte(humanRoomsJSON))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Normalize()
		opts.Rooms = cfg
	}
	return opts
}

func humanHub(t *testing.T, rooms bool, goal *types.GoalInput) (*world.Hub, queue.Queue, string) {
	t.Helper()
	dir := t.TempDir()
	q := queue.New()
	hub, created, err := world.BootstrapSession(context.Background(), humanOpts(t, dir, rooms, goal, ""), q)
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("expected a new session")
	}
	return hub, q, dir
}

// drain empties the agents' wake queues.
func drain(q queue.Queue, agents ...string) {
	for _, a := range agents {
		q.Agent(a).Pending()
	}
}

func woken(q queue.Queue, agent string) bool { return q.Depth(agent) > 0 }

func humanSay(id, text, room string) types.HumanAction {
	return types.HumanAction{ID: id, Action: types.Action{SchemaVersion: types.ActionSchemaVersion, Action: types.ActionSay, Text: text, Room: room}}
}

func listAll(t *testing.T, hub *world.Hub, stream types.StreamID) []types.Event {
	t.Helper()
	evs, err := hub.ListEventsAfter(context.Background(), "Ada", stream, -1, 0) // Ada sits in every test room
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func waitEvents(t *testing.T, hub *world.Hub, stream types.StreamID) []types.WaitPayload {
	t.Helper()
	var out []types.WaitPayload
	for _, ev := range listAll(t, hub, stream) {
		if !types.IsWaitEventType(ev.EventType) {
			continue
		}
		var wp types.WaitPayload
		if err := json.Unmarshal(ev.Payload, &wp); err != nil {
			t.Fatal(err)
		}
		out = append(out, wp)
	}
	return out
}

func TestHumanSeatIsAParticipant(t *testing.T) {
	hub, _, _ := humanHub(t, true, nil)
	if !hub.IsHuman("Anna Berger") || hub.IsHuman("Ada") {
		t.Fatal("IsHuman wrong")
	}
	if got := hub.RoomsForAgent("Anna Berger"); len(got) != 1 || got[0] != "cabinet" {
		t.Fatalf("rooms of the human = %v", got)
	}
	states := hub.AgentStates()
	if states["Anna Berger"] != types.AgentActive {
		t.Fatalf("human state = %q, want ACTIVE", states["Anna Berger"])
	}
}

func TestHumanNameMustBeUnique(t *testing.T) {
	opts := humanOpts(t, t.TempDir(), false, nil, "")
	opts.Humans[0].Name = "Ada"
	if _, _, err := world.BootstrapSession(context.Background(), opts, queue.New()); err == nil {
		t.Fatal("a human named like an agent was accepted")
	}
}

func TestHumanActionsAreValidatedLikeAgents(t *testing.T) {
	ctx := context.Background()
	hub, _, _ := humanHub(t, true, nil)
	// Say in the human's room.
	out, err := hub.SubmitHumanAction(ctx, "Anna Berger", humanSay("a1", "Good evening, cabinet.", ""))
	if err != nil || len(out.Events) != 1 || out.Events[0].StreamID != types.RoomStream("cabinet") {
		t.Fatalf("say: %+v %v", out, err)
	}
	// Say in a room the human is not in: rejected.
	_, err = hub.SubmitHumanAction(ctx, "Anna Berger", humanSay("a2", "hello", "security"))
	var verr *world.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("say outside the human's rooms: err = %v, want a validation error", err)
	}
	// Whisper to someone sharing a room: applied. To someone sharing none: rejected.
	if _, err := hub.SubmitHumanAction(ctx, "Anna Berger", types.HumanAction{ID: "a3", Action: types.Action{SchemaVersion: 2, Action: types.ActionWhisper, To: "Bo", Text: "a word"}}); err != nil {
		t.Fatalf("whisper to Bo: %v", err)
	}
	if _, err := hub.SubmitHumanAction(ctx, "Anna Berger", types.HumanAction{ID: "a4", Action: types.Action{SchemaVersion: 2, Action: types.ActionWhisper, To: "Cy", Text: "a word"}}); !errors.As(err, &verr) {
		t.Fatalf("whisper to Cy (no shared room): err = %v", err)
	}
	// An agent may whisper to the human.
	d := types.Decision{DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(), SessionID: hub.SessionID(), AgentID: "Bo",
		Action: types.Action{SchemaVersion: 2, Action: types.ActionWhisper, To: "Anna Berger", Text: "between us"}, Stage: types.StageDecisionPersisted}
	if err := hub.ValidateAction("Bo", d.Action); err != nil {
		t.Fatalf("whisper to the human: %v", err)
	}
	if _, err := hub.ApplyDecision(ctx, d); err != nil {
		t.Fatal(err)
	}
	priv, err := hub.ListEventsAfter(ctx, "Anna Berger", types.PrivateStream("Anna Berger"), -1, 0)
	if err != nil || len(priv) != 1 {
		t.Fatalf("human's private stream: %d events, err %v", len(priv), err)
	}
}

func TestHumanActionIsIdempotent(t *testing.T) {
	ctx := context.Background()
	hub, _, dir := humanHub(t, true, nil)
	if _, err := hub.SubmitHumanAction(ctx, "Anna Berger", humanSay("same", "once", "cabinet")); err != nil {
		t.Fatal(err)
	}
	out, err := hub.SubmitHumanAction(ctx, "Anna Berger", humanSay("same", "once", "cabinet"))
	if err != nil || !out.Duplicate {
		t.Fatalf("second submit: %+v %v, want duplicate", out, err)
	}
	// After a restart the applied set is rebuilt from the decision records.
	hub2, _, err := world.BootstrapSession(ctx, humanOpts(t, dir, true, nil, ""), queue.New())
	if err != nil {
		t.Fatal(err)
	}
	out, err = hub2.SubmitHumanAction(ctx, "Anna Berger", humanSay("same", "once", "cabinet"))
	if err != nil || !out.Duplicate {
		t.Fatalf("submit after restart: %+v %v, want duplicate", out, err)
	}
	n := 0
	for _, ev := range listAll(t, hub2, types.RoomStream("cabinet")) {
		if ev.EventType == types.EventMessage {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d messages, want 1", n)
	}
}

func agentSay(t *testing.T, hub *world.Hub, agent, text, room string) types.Event {
	t.Helper()
	d := sayDecision(hub, agent, text, room, nil)
	out, err := hub.ApplyDecision(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	return out.Events[0]
}

func TestAddressOpensWaitAndHoldsTheRoom(t *testing.T) {
	ctx := context.Background()
	hub, q, _ := humanHub(t, true, nil)
	drain(q, "Ada", "Bo", "Cy")

	agentSay(t, hub, "Ada", "Anna, what does Linz need tonight?", "cabinet")
	waits := hub.OpenWaits()
	if len(waits) != 1 || waits[0].Room != "cabinet" || waits[0].Human != "Anna Berger" || waits[0].AskedBy != "Ada" {
		t.Fatalf("open waits = %+v", waits)
	}
	if woken(q, "Bo") {
		t.Fatal("Bo was woken by the message that opened the wait")
	}
	// Another message in the waiting room is accepted and wakes nobody.
	agentSay(t, hub, "Ada", "Take your time.", "cabinet")
	if woken(q, "Bo") {
		t.Fatal("Bo was woken during the wait")
	}
	// Another room is unaffected.
	agentSay(t, hub, "Ada", "Security, status?", "security")
	if !woken(q, "Cy") {
		t.Fatal("Cy (another room) was not woken")
	}
	// The human answers: the wait closes and the room is woken.
	if _, err := hub.SubmitHumanAction(ctx, "Anna Berger", humanSay("r1", "Generators for the hospital first.", "cabinet")); err != nil {
		t.Fatal(err)
	}
	if len(hub.OpenWaits()) != 0 {
		t.Fatal("the wait is still open after the answer")
	}
	if !woken(q, "Bo") || !woken(q, "Ada") {
		t.Fatal("the room was not woken by the answer")
	}
	ws := waitEvents(t, hub, types.RoomStream("cabinet"))
	if len(ws) != 2 || ws[1].Reason != types.WaitAnswered {
		t.Fatalf("wait events = %+v", ws)
	}
	m := hub.Metrics().Snapshot().Human
	if m == nil || m.WaitsOpened != 1 || m.WaitsAnswered != 1 || m.Addressed != 1 || m.AddressedBy["Ada"] != 1 {
		t.Fatalf("human metrics = %+v", m)
	}
}

func TestWaitClosesOnPassAndDeadline(t *testing.T) {
	ctx := context.Background()
	hub, q, _ := humanHub(t, true, nil)

	agentSay(t, hub, "Bo", "Ms Berger, your view?", "cabinet")
	if len(hub.OpenWaits()) != 1 {
		t.Fatal("no wait opened")
	}
	if _, err := hub.SubmitHumanAction(ctx, "Anna Berger", types.HumanAction{ID: "p1", Action: types.Action{SchemaVersion: 2, Action: types.ActionWait}}); err != nil {
		t.Fatal(err)
	}
	if len(hub.OpenWaits()) != 0 {
		t.Fatal("pass did not close the wait")
	}

	drain(q, "Ada", "Bo", "Cy")
	agentSay(t, hub, "Bo", "Anna?", "cabinet")
	deadline := hub.OpenWaits()[0].Deadline
	if n := hub.CloseExpiredWaits(ctx, deadline.Add(-time.Second)); n != 0 {
		t.Fatal("a wait closed before its deadline")
	}
	if n := hub.CloseExpiredWaits(ctx, deadline); n != 1 {
		t.Fatal("the wait did not time out at its deadline")
	}
	if !woken(q, "Ada") {
		t.Fatal("the room was not woken when the wait timed out")
	}
	ws := waitEvents(t, hub, types.RoomStream("cabinet"))
	reasons := []string{}
	for _, w := range ws {
		if w.Reason != "" {
			reasons = append(reasons, w.Reason)
		}
	}
	if len(reasons) != 2 || reasons[0] != types.WaitPassed || reasons[1] != types.WaitTimedOut {
		t.Fatalf("close reasons = %v", reasons)
	}
}

func TestWhisperToHumanOpensNoWait(t *testing.T) {
	ctx := context.Background()
	hub, _, _ := humanHub(t, true, nil)
	d := types.Decision{DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(), SessionID: hub.SessionID(), AgentID: "Ada",
		Action: types.Action{SchemaVersion: 2, Action: types.ActionWhisper, To: "Anna Berger", Text: "Anna, back me on the generators."}, Stage: types.StageDecisionPersisted}
	if _, err := hub.ApplyDecision(ctx, d); err != nil {
		t.Fatal(err)
	}
	if len(hub.OpenWaits()) != 0 {
		t.Fatal("a whisper opened a wait")
	}
}

func TestAddressInAnotherRoomOpensNoWait(t *testing.T) {
	hub, _, _ := humanHub(t, true, nil)
	agentSay(t, hub, "Cy", "Anna Berger is not here, but she will hear of this.", "security")
	if len(hub.OpenWaits()) != 0 {
		t.Fatal("naming the human in a room they are not in opened a wait")
	}
}

func TestOpenWaitSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	hub, _, dir := humanHub(t, true, nil)
	agentSay(t, hub, "Ada", "Anna, a word?", "cabinet")
	hub2, _, err := world.BootstrapSession(ctx, humanOpts(t, dir, true, nil, ""), queue.New())
	if err != nil {
		t.Fatal(err)
	}
	if w := hub2.OpenWaits(); len(w) != 1 || w[0].Room != "cabinet" {
		t.Fatalf("open waits after restart = %+v", w)
	}
}

func TestHumanCountsForGoalMajority(t *testing.T) {
	ctx := context.Background()
	goal := types.SimpleGoal("plan", "staged")
	hub, _, _ := humanHub(t, false, &goal)
	// Three agents and one human: a majority is three.
	if got := hub.Config().Goal.Endorsements; got != 3 {
		t.Fatalf("endorsements = %d, want 3 (majority of four participants)", got)
	}
	endorse := func(who string) {
		key := types.EndorsementKey("plan", who)
		if who == "Anna Berger" {
			if _, err := hub.SubmitHumanAction(ctx, who, types.HumanAction{ID: "e1", Action: types.Action{SchemaVersion: 2, Action: types.ActionChangeState, Key: key, Value: json.RawMessage(`"staged"`)}}); err != nil {
				t.Fatal(err)
			}
			return
		}
		if _, err := hub.ApplyChangeState(ctx, who, key, json.RawMessage(`"staged"`), nil, types.NewActionID()); err != nil {
			t.Fatal(err)
		}
	}
	endorse("Ada")
	endorse("Anna Berger")
	if hub.GoalProgress().Reached {
		t.Fatal("goal reached with two of three endorsements")
	}
	endorse("Bo")
	if !hub.GoalProgress().Reached {
		t.Fatalf("goal not reached with the human's endorsement: %+v", hub.GoalProgress())
	}
}

func TestHumanCannotEndorseForAnother(t *testing.T) {
	ctx := context.Background()
	goal := types.SimpleGoal("plan", "staged")
	hub, _, _ := humanHub(t, false, &goal)
	_, err := hub.SubmitHumanAction(ctx, "Anna Berger", types.HumanAction{ID: "x", Action: types.Action{SchemaVersion: 2, Action: types.ActionChangeState, Key: types.EndorsementKey("plan", "Ada"), Value: json.RawMessage(`"staged"`)}})
	var verr *world.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("endorsing for an agent: err = %v", err)
	}
}

func TestHumanStopLeavesAndClosesWaits(t *testing.T) {
	ctx := context.Background()
	hub, _, _ := humanHub(t, false, nil)
	agentSay(t, hub, "Ada", "Anna, are you with us?", "")
	if len(hub.OpenWaits()) != 1 {
		t.Fatal("no wait opened in the shared room")
	}
	if _, err := hub.SubmitHumanAction(ctx, "Anna Berger", types.HumanAction{ID: "bye", Action: types.Action{SchemaVersion: 2, Action: types.ActionStop}}); err != nil {
		t.Fatal(err)
	}
	if hub.AgentStates()["Anna Berger"] != types.AgentStopped {
		t.Fatal("the human is not STOPPED after leaving")
	}
	if len(hub.OpenWaits()) != 0 {
		t.Fatal("leaving did not close the wait")
	}
	_, err := hub.SubmitHumanAction(ctx, "Anna Berger", humanSay("late", "one more thing", ""))
	var verr *world.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("acting after leaving: err = %v", err)
	}
	agentSay(t, hub, "Ada", "Anna has gone.", "")
	if len(hub.OpenWaits()) != 0 {
		t.Fatal("a wait opened for a human who left")
	}
}

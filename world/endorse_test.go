package world_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

func endorsementHub(t *testing.T) (*world.Hub, string) {
	t.Helper()
	one := 1
	in := types.GoalInput{
		Key:              "decision",
		OneOf:            []json.RawMessage{json.RawMessage(`"province"`), json.RawMessage(`"all-at-once"`)},
		EndorsementsSpec: "4",
		ClosingTurns:     &one,
	}
	return bootstrapWithGoal(t, &in, "Ada", "Bo", "Cy", "Di")
}

func changeStateAction(agent, key, value string) types.Action {
	return types.Action{
		SchemaVersion: 1,
		Action:        types.ActionChangeState,
		Key:           key,
		Value:         json.RawMessage(value),
	}
}

func applyDecisionState(t *testing.T, hub *world.Hub, agent, key, value string) (world.ApplyOutcome, error) {
	t.Helper()
	d := types.Decision{
		DecisionID: types.NewDecisionID(),
		ActionID:   types.NewActionID(),
		SessionID:  hub.SessionID(),
		AgentID:    agent,
		Action:     changeStateAction(agent, key, value),
		Stage:      types.StageDecisionPersisted,
	}
	return hub.ApplyDecision(context.Background(), d)
}

func stateEventCount(t *testing.T, hub *world.Hub) int {
	t.Helper()
	evs, err := hub.Observer().AllStateEvents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

// An agent writes its own endorsement key with a goal-allowed value:
// applied. The value must be one the goal allows (or null to withdraw).
func TestEndorsementOwnKeyAllowed(t *testing.T) {
	hub, _ := endorsementHub(t)

	if err := hub.ValidateAction("Ada", changeStateAction("Ada", "decision", `"province"`)); err != nil {
		t.Fatalf("goal key write rejected: %v", err)
	}
	if err := hub.ValidateAction("Ada", changeStateAction("Ada", types.EndorsementKey("decision", "Ada"), `"province"`)); err != nil {
		t.Fatalf("own endorsement rejected: %v", err)
	}
	if _, err := applyDecisionState(t, hub, "Ada", types.EndorsementKey("decision", "Ada"), `"province"`); err != nil {
		t.Fatalf("own endorsement apply: %v", err)
	}
	// Withdrawal (null) is allowed.
	if err := hub.ValidateAction("Ada", changeStateAction("Ada", types.EndorsementKey("decision", "Ada"), `null`)); err != nil {
		t.Fatalf("withdrawal rejected: %v", err)
	}
	// A value the goal does not allow is rejected.
	err := hub.ValidateAction("Bo", changeStateAction("Bo", types.EndorsementKey("decision", "Bo"), `"nonsense"`))
	if err == nil || !strings.Contains(err.Error(), "goal allows") {
		t.Fatalf("disallowed endorsement value accepted: %v", err)
	}
}

// Writing ANOTHER agent's endorsement key is a permission error; the
// rejection is never partially applied (no state event).
func TestEndorsementOtherAgentsKeyRejected(t *testing.T) {
	hub, _ := endorsementHub(t)
	before := stateEventCount(t, hub)

	err := hub.ValidateAction("Ada", changeStateAction("Ada", types.EndorsementKey("decision", "Bo"), `"province"`))
	if err == nil || !strings.Contains(err.Error(), "own endorsement key") {
		t.Fatalf("other-agent endorsement accepted: %v", err)
	}
	// The central application path rejects it too, with no commit.
	_, aerr := applyDecisionState(t, hub, "Ada", types.EndorsementKey("decision", "Bo"), `"province"`)
	if aerr == nil {
		t.Fatal("ApplyDecision committed another agent's endorsement key")
	}
	if n := stateEventCount(t, hub); n != before {
		t.Fatalf("state events %d -> %d: rejected action was partially applied", before, n)
	}
	if _, ok := hub.StateSnapshot()[types.EndorsementKey("decision", "Bo")]; ok {
		t.Fatal("rejected endorsement key appears in the state snapshot")
	}
}

// Writes to the reserved namespace are rejected when no goal is
// configured, and when the namespace belongs to a different goal key.
func TestEndorsementNamespaceWithoutGoal(t *testing.T) {
	ctx := context.Background()
	// No goal configured.
	hub, _ := bootstrap(t, "Ada", "Bo")
	err := hub.ValidateAction("Ada", changeStateAction("Ada", "decision/endorse/Ada", `"x"`))
	if err == nil || !strings.Contains(err.Error(), "configured session goal") {
		t.Fatalf("endorsement without goal: %v", err)
	}
	if _, aerr := hub.ApplyChangeState(ctx, "Ada", "decision/endorse/Ada", json.RawMessage(`"x"`), nil, ""); aerr == nil {
		t.Fatal("ApplyChangeState committed an endorsement key without a goal")
	}

	// A different goal key's namespace.
	hub2, _ := endorsementHub(t)
	err = hub2.ValidateAction("Ada", changeStateAction("Ada", "verdict/endorse/Ada", `"province"`))
	if err == nil || !strings.Contains(err.Error(), "belongs to goal key") {
		t.Fatalf("foreign namespace: %v", err)
	}
	// Any other "/" key is rejected too.
	if err := hub2.ValidateAction("Ada", changeStateAction("Ada", "foo/bar", `"x"`)); err == nil {
		t.Fatal("arbitrary slash key accepted")
	}
}

// Interventions may set the goal key but may not write endorsement keys
// (they cannot endorse on an agent's behalf).
func TestInterventionCanSetGoalButNotEndorse(t *testing.T) {
	ctx := context.Background()
	hub, _ := endorsementHub(t)
	if _, err := hub.ApplyChangeState(ctx, "operator", "decision", json.RawMessage(`"province"`), nil, "act-op-1"); err != nil {
		t.Fatalf("operator goal-key write rejected: %v", err)
	}
	// The operator's own name is not an endorsement slot: rejected.
	if _, err := hub.ApplyChangeState(ctx, "operator", types.EndorsementKey("decision", "operator"), json.RawMessage(`"province"`), nil, "act-op-2"); err == nil {
		t.Fatal("operator endorsed on its own behalf")
	}
	// Even naming a real agent does not help: only that agent may write.
	if _, err := hub.ApplyChangeState(ctx, "operator", types.EndorsementKey("decision", "Ada"), json.RawMessage(`"province"`), nil, "act-op-3"); err == nil {
		t.Fatal("operator endorsed on Ada's behalf")
	}
	if _, ok := hub.StateSnapshot()[types.EndorsementKey("decision", "Ada")]; ok {
		t.Fatal("operator endorsement committed")
	}
}

// Goal keys and endorsement keys wake EVERY agent regardless of state
// subscriptions.
func TestGoalKeysWakeAllAgents(t *testing.T) {
	ctx := context.Background()
	zero := 0
	in := types.GoalInput{Key: "decision", Exists: true, EndorsementsSpec: "1", ClosingTurns: &zero}
	hub := subGoalHub(t, &in) // nobody subscribes to "decision" or endorsements
	consume := func(agents ...string) {
		for _, a := range agents {
			select {
			case <-hub.Queue().Agent(a).Ch():
			default:
			}
		}
	}
	val := json.RawMessage(`"x"`)
	if _, err := hub.ApplyChangeState(ctx, "Ada", "decision", val, nil, "act-w1"); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"Ada", "Bo", "Cy"} {
		if hub.Queue().Depth(a) != 1 {
			t.Fatalf("agent %s not woken by the goal key (subscription rule leaked)", a)
		}
	}
	consume("Ada", "Bo", "Cy")
	if _, err := hub.ApplyChangeState(ctx, "Bo", types.EndorsementKey("decision", "Bo"), val, nil, "act-w2"); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"Ada", "Bo", "Cy"} {
		if hub.Queue().Depth(a) != 1 {
			t.Fatalf("agent %s not woken by the endorsement key", a)
		}
	}
	consume("Ada", "Bo", "Cy")
	// An unrelated key still wakes only its subscribers.
	if _, err := hub.ApplyChangeState(ctx, "Ada", "weather", val, nil, "act-w3"); err != nil {
		t.Fatal(err)
	}
	if hub.Queue().Depth("Ada") != 1 {
		t.Fatal("weather write did not wake its subscriber")
	}
	if hub.Queue().Depth("Cy") != 1 {
		t.Fatal("Cy woken by an uninteresting key")
	}
}

// subGoalHub bootstraps a goal session whose agents only subscribe to
// the "weather" key.
func subGoalHub(t *testing.T, in *types.GoalInput) *world.Hub {
	t.Helper()
	hub, _, err := world.BootstrapSession(context.Background(), world.BootstrapOptions{
		DataDir:       t.TempDir(),
		Topic:         "wake test",
		Agents:        []string{"Ada", "Bo", "Cy"},
		Subscriptions: map[string][]string{"Ada": {"weather"}, "Bo": {"weather"}, "Cy": {"weather"}},
		Goal:          in,
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	return hub
}

// Endorsement keys must work for real agent names: names contain spaces
// (and other ordinary punctuation), which the plain-key charset forbids.
// The agent part of an endorsement key is matched by exact equality with
// the caller's own agent ID, so it is exempt from the key charset — only
// printability and the namespace rules apply.
func TestEndorsementKeyWithSpaceInAgentName(t *testing.T) {
	in := types.GoalInput{
		Key:              "decision",
		OneOf:            []json.RawMessage{json.RawMessage(`"province"`), json.RawMessage(`"all-at-once"`)},
		EndorsementsSpec: "majority",
	}
	hub, _ := bootstrapWithGoal(t, &in, "Beate Meinl-Reisinger", "Klaudia Tanner", "Ada", "Ada\n")

	if _, err := applyDecisionState(t, hub, "Klaudia Tanner", "decision", `"province"`); err != nil {
		t.Fatalf("goal key write: %v", err)
	}
	key := types.EndorsementKey("decision", "Beate Meinl-Reisinger")
	if err := hub.ValidateAction("Beate Meinl-Reisinger", changeStateAction("Beate Meinl-Reisinger", key, `"province"`)); err != nil {
		t.Fatalf("own endorsement with a spaced name rejected: %v", err)
	}
	if _, err := applyDecisionState(t, hub, "Beate Meinl-Reisinger", key, `"province"`); err != nil {
		t.Fatalf("own endorsement apply: %v", err)
	}
	// Klaudia's direct goal-key write counts as her endorsement: the
	// tally shows both spaced names on "province" (2 of the 3 needed).
	prog := hub.GoalProgress()
	if len(prog.Tally) != 1 || prog.Tally[0].Endorsers == nil {
		t.Fatalf("tally = %+v, want the province group", prog)
	}
	got := map[string]bool{}
	for _, e := range prog.Tally[0].Endorsers {
		got[e] = true
	}
	if !got["Beate Meinl-Reisinger"] || !got["Klaudia Tanner"] || prog.Best != 2 {
		t.Fatalf("endorsers = %v (best %d), want the two spaced names", prog.Tally[0].Endorsers, prog.Best)
	}
	// Another agent may not write the spaced key.
	if err := hub.ValidateAction("Klaudia Tanner", changeStateAction("Klaudia Tanner", key, `"province"`)); err == nil {
		t.Fatal("foreign endorsement with a spaced name accepted")
	}
	// A non-printable agent part stays rejected even when the agent exists.
	bad := types.EndorsementKey("decision", "Ada\n")
	err := hub.ValidateAction("Ada\n", changeStateAction("Ada\n", bad, `"province"`))
	if err == nil || !strings.Contains(err.Error(), "printable") {
		t.Fatalf("non-printable endorsement agent part: %v", err)
	}
}

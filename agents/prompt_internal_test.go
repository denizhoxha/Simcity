package agents

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

// msgEvent builds one public message event with the given text.
func msgEvent(id string, seq int64, actor, text string) types.Event {
	pl, _ := json.Marshal(types.MessagePayload{Text: text})
	return types.Event{
		EventID:   id,
		StreamID:  types.StreamPublic,
		StreamSeq: seq,
		EventType: types.EventMessage,
		Actor:     actor,
		Payload:   pl,
	}
}

// Gap 3: the empty-session placeholder is written ONCE (it used to be
// written twice when no public message rendered).
func TestNothingYetWrittenOnce(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "gap 3 fixture", Agents: []string{"Ada", "Bo"},
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{id: "Ada", hub: hub, cfg: &RunnerConfig{}}
	pb := DefaultPromptBudget()
	out := a.assembleUserPrompt(ctx, promptSections{
		Budget: &pb, SysTokens: 10,
		NoEvents: "(none)",
	})
	if n := strings.Count(out, "(nothing yet"); n != 1 {
		t.Fatalf("placeholder written %d times, want exactly 1:\n%s", n, out)
	}
	if !strings.Contains(out, "## Public conversation (recent)\n") {
		t.Fatal("public section header missing")
	}
}

// Gap 3: coverage before depth. A must-cover candidate that does not fit
// as full text still gets an excerpt line; a candidate upgraded to full
// text is rendered once and loses its excerpt; must-cover excerpts that
// alone exceed the budget are taken by score and the rest stay missing.
func TestPlanSelectionCoverageBeforeDepth(t *testing.T) {
	pb := DefaultPromptBudget()
	agent := "Ada"
	none := func(types.Event) bool { return false }
	all := func(types.Event) bool { return true }
	long := strings.Repeat("word ", 400) // far too big for a small budget

	big := msgEvent("evt_big", 10, "Bo", "Ada, "+long)
	small := msgEvent("evt_small", 11, "Cy", "short line for Ada")
	cands := []retrievalCandidate{
		{Event: big, Line: "- [public#10] Bo message: Ada, " + long},
		{Event: small, Line: "- [public#11] Cy message: short line for Ada"},
	}
	exLine, _ := excerptLine(big)
	budget := EstimateTokens("- [public#11] Cy message: short line for Ada") +
		EstimateTokens(labelLine(types.OriginWitnessed, exLine)) + 5

	// Only the small full text and one excerpt fit.
	plan := planSelection(agent, pb, cands, nil, budget, func(ev types.Event) bool { return ev.EventID == "evt_big" })
	if !plan.excerpt["evt_big"] || plan.full["evt_big"] {
		t.Fatalf("must-cover big message: excerpt=%v full=%v, want excerpt only", plan.excerpt["evt_big"], plan.full["evt_big"])
	}
	if plan.excerptUsed > budget || plan.fullToks+plan.excerptUsed > budget {
		t.Fatalf("over budget: full=%d excerpt=%d budget=%d", plan.fullToks, plan.excerptUsed, budget)
	}

	// With room for the big full text, it upgrades and the excerpt line
	// disappears (rendered once, as full text).
	bigger := budget + EstimateTokens("- [public#10] Bo message: Ada, "+long)
	plan = planSelection(agent, pb, cands, nil, bigger, all)
	if !plan.full["evt_big"] || plan.excerpt["evt_big"] {
		t.Fatalf("upgrade: full=%v excerpt=%v, want full only", plan.full["evt_big"], plan.excerpt["evt_big"])
	}

	// Must-cover excerpts that alone exceed the budget: taken by score,
	// the rest are left out entirely (counted as missing).
	huge1 := msgEvent("evt_h1", 12, "Bo", "one "+long)
	huge2 := msgEvent("evt_h2", 13, "Cy", "two "+long)
	c2 := []retrievalCandidate{
		{Event: huge1, Line: "- [public#12] Bo message: one " + long},
		{Event: huge2, Line: "- [public#13] Cy message: two " + long},
	}
	exLine2, _ := excerptLine(huge1)
	tight := EstimateTokens(labelLine(types.OriginWitnessed, exLine2)) + 2
	plan = planSelection(agent, pb, c2, nil, tight, all)
	rendered := 0
	for _, id := range []string{"evt_h1", "evt_h2"} {
		if plan.full[id] || plan.excerpt[id] {
			rendered++
		}
	}
	if rendered != 1 {
		t.Fatalf("tight budget rendered %d of 2 must-covers, want exactly 1", rendered)
	}

	// Everything fits: everything is full text, no excerpts.
	plan = planSelection(agent, pb, cands, nil, 1_000_000, none)
	if !plan.full["evt_big"] || !plan.full["evt_small"] || len(plan.excerpt) != 0 {
		t.Fatalf("under budget: full=%v excerpt=%v", plan.full, plan.excerpt)
	}

	// Determinism: identical inputs produce identical plans.
	a1 := planSelection(agent, pb, cands, nil, budget, all)
	a2 := planSelection(agent, pb, cands, nil, budget, all)
	if len(a1.full) != len(a2.full) || len(a1.excerpt) != len(a2.excerpt) || a1.fullToks != a2.fullToks {
		t.Fatalf("non-deterministic plan: %+v vs %+v", a1, a2)
	}
}

// Gap 3: the must-cover rule in assembly — under a binding budget every
// private message renders as full text or a marked excerpt (the probe's
// "visible" definition), so nothing silently vanishes.
func TestPrivateCoverageUnderBindingBudget(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "coverage fixture", Agents: []string{"Ada", "Bo"},
		PrivateChannel: true,
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	apply := func(agent string, action types.Action) {
		t.Helper()
		d := types.Decision{
			DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
			SessionID: hub.SessionID(), AgentID: agent, Action: action,
			Stage: types.StageDecisionPersisted,
		}
		if _, err := hub.ApplyDecision(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	long := strings.Repeat("secret paragraph ", 120)
	apply("Bo", types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Ada", Text: "first " + long})
	apply("Bo", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Ada", Text: "second " + long})
	apply("Ada", types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Bo", Text: "reply " + long})

	recv, _ := hub.ListEventsAfter(ctx, "Ada", types.PrivateStream("Ada"), 0, 0)
	sent, _ := hub.ListEventsAfter(ctx, "Ada", types.PrivateSentStream("Ada"), 0, 0)
	if len(recv) != 2 || len(sent) != 1 {
		t.Fatalf("fixture: recv=%d sent=%d, want 2/1", len(recv), len(sent))
	}
	a := &Agent{id: "Ada", hub: hub, cfg: &RunnerConfig{}}
	pb := DefaultPromptBudget()
	// A binding budget: far below the demand of three long messages.
	pb.TotalTokens = 1500
	out := a.assembleUserPrompt(ctx, promptSections{
		Digest: nil, Recv: recv, Sent: sent, Budget: &pb, NoEvents: "(none)", SysTokens: 100,
	})
	for _, ev := range append(append([]types.Event{}, recv...), sent...) {
		pl, _ := types.DecodePrivateNote(ev.Payload)
		_ = pl
		text, ok := eventPayloadText(ev)
		if !ok {
			continue
		}
		full := strings.Contains(out, text)
		excerpt := hasExcerptLine(out, ev)
		if !full && !excerpt {
			t.Fatalf("private message %s vanished under a binding budget", ev.EventID)
		}
	}
}

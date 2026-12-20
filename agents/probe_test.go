package agents_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"corridor/agents"
	"corridor/llm"
	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

// probeFixture builds a durable session with known private traffic:
//
//	public: 1 whisper stub (Ada->Bo), 2 "Ada, generators..." (Bo),
//	        3 note stub (Bo->Ada), 4 "Understood." (Ada)
//	private received by Bo: Ada's whisper "probe-secret-alpha"
//	private sent by Bo:     Bo's note "probe-secret-beta" to Ada
func probeFixture(t *testing.T) (dir, sessionID string) {
	t.Helper()
	dir = t.TempDir()
	ctx := context.Background()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "probe fixture", Agents: []string{"Ada", "Bo"},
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
	apply("Ada", types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Bo", Text: "probe-secret-alpha"})
	apply("Bo", types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "Ada, the generators are staged"})
	apply("Bo", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Ada", Text: "probe-secret-beta"})
	apply("Ada", types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "Understood, Bo."})
	return dir, hub.SessionID()
}

// The recall probe measures, deterministically and without an LLM,
// whether the text of private events received/sent before a position is
// present in the agent's prompt: below 1.0 with the pre-STEP-1 builder
// baseline, 1.0 with the STEP-1 builder while under budget.
func TestRecallProbeDeterministic(t *testing.T) {
	dir, sessionID := probeFixture(t)
	ctx := context.Background()
	personas := personas("Ada", "Bo")

	legacy, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: sessionID, Personas: personas,
		Agent: "Bo", Legacy: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Mode != "legacy" {
		t.Fatalf("mode = %q", legacy.Mode)
	}
	if legacy.Received.Total != 1 || legacy.Received.Recall >= 1.0 {
		t.Fatalf("legacy received recall = %+v, want total 1 and recall < 1.0 (pre-STEP-1 bug)", legacy.Received)
	}
	if legacy.Sent.Total != 1 || legacy.Sent.Recall != 0 {
		t.Fatalf("legacy sent recall = %+v, want total 1 and recall 0 (sender never saw its text)", legacy.Sent)
	}
	if legacy.PublicAddressed.Total != 1 || legacy.PublicAddressed.Recall != 1.0 {
		t.Fatalf("legacy public recall = %+v, want 1.0", legacy.PublicAddressed)
	}

	current, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: sessionID, Personas: personas,
		Agent: "Bo",
	})
	if err != nil {
		t.Fatal(err)
	}
	if current.Received.Total != 1 || current.Received.Recall != 1.0 {
		t.Fatalf("current received recall = %+v, want 1.0", current.Received)
	}
	if current.Sent.Total != 1 || current.Sent.Recall != 1.0 {
		t.Fatalf("current sent recall = %+v, want 1.0", current.Sent)
	}
	if current.PublicAddressed.Recall != 1.0 {
		t.Fatalf("current public recall = %+v, want 1.0", current.PublicAddressed)
	}
	if current.PromptTokens <= 0 {
		t.Fatal("probe did not estimate prompt tokens")
	}

	// The report is written as an observer artifact under the session.
	art := filepath.Join(dir, sessionID, "artifacts", "recall_probe_Bo_current.json")
	data, err := os.ReadFile(art)
	if err != nil {
		t.Fatalf("probe artifact missing: %v", err)
	}
	var rep agents.ProbeReport
	if err := json.Unmarshal(data, &rep); err != nil || rep.AgentID != "Bo" {
		t.Fatalf("artifact content = %s (err %v)", data, err)
	}

	// A position before Bo's own note: only the received whisper counts.
	positional, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: sessionID, Personas: personas,
		Agent: "Bo", PositionSeq: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if positional.Received.Total != 1 || positional.Sent.Total != 0 {
		t.Fatalf("positional populations = recv %+v sent %+v, want 1 and 0", positional.Received, positional.Sent)
	}
	if positional.Received.Recall != 1.0 {
		t.Fatalf("positional received recall = %+v", positional.Received)
	}
}

// Optional LLM scoring (behind the flag): a question whose answer is one
// source event, compared against the source text.
func TestRecallProbeLLMScoring(t *testing.T) {
	dir, sessionID := probeFixture(t)
	ctx := context.Background()
	personas := personas("Ada", "Bo")

	// Correct answer for the received whisper, wrong for the sent note: the
	// scripted model answers by question marker.
	good := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{MatchOn: "What did Ada tell you privately?", Content: "probe-secret-alpha"},
		llm.ScriptedResponse{Content: "UNKNOWN"},
	)
	rep, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: sessionID, Personas: personas,
		Agent: "Bo", LLM: good,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Bo's private population = 1 received + 1 sent = 2 questions.
	if len(rep.LLM) != 2 {
		t.Fatalf("LLM probe items = %d, want 2", len(rep.LLM))
	}
	alphaOK, betaOK := false, false
	for _, item := range rep.LLM {
		switch {
		case strings.Contains(item.EventID, "whisper-Bo"):
			alphaOK = item.Present
		case strings.Contains(item.EventID, "note-sent-Ada"):
			betaOK = !item.Present
		}
	}
	if !alphaOK || !betaOK {
		t.Fatalf("LLM scoring wrong: alpha present=%v, beta absent=%v: %+v", alphaOK, betaOK, rep.LLM)
	}

	// Wrong answer: nothing present.
	bad := llm.NewScripted(llm.Config{}, llm.ScriptedResponse{Content: "UNKNOWN"})
	rep2, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: sessionID, Personas: personas,
		Agent: "Bo", LLM: bad,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range rep2.LLM {
		if item.Present {
			t.Fatalf("LLM scoring matched on UNKNOWN: %+v", item)
		}
	}
}

// EstimateTokens is the single documented estimator (chars/4, rounded up).
func TestEstimateTokens(t *testing.T) {
	if got := agents.EstimateTokens(""); got != 0 {
		t.Fatalf("empty = %d", got)
	}
	if got := agents.EstimateTokens("abcd"); got != 1 {
		t.Fatalf("4 chars = %d, want 1", got)
	}
	if got := agents.EstimateTokens("abcde"); got != 2 {
		t.Fatalf("5 chars = %d, want 2", got)
	}
}

// On a long fixture under a binding budget, M1 relevance selection keeps
// the addressed private event that is relevant to the current topic, while
// recency-only selection drops it: the addressed-subset recall improves
// from 0.0 to 1.0.
func TestRecallProbeLongFixtureRelevanceBeatsRecency(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	pb := agents.DefaultPromptBudget()
	pb.TotalTokens = 900 // binding: the private section cannot hold everything
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "long fixture", Agents: []string{"Ada", "Bo", "Cy"},
		PrivateChannel: true, PromptBudget: pb,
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
	// The old, relevant, addressed private message (seq 1).
	apply("Ada", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: "Bo, the generators plan is confirmed for tonight"})
	// Two decades of irrelevant private noise.
	for i := 0; i < 20; i++ {
		apply("Cy", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: "weather chatter number " + itoaStr(i)})
	}
	// Public chatter; the current topic is the generators plan.
	apply("Ada", types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "the generators plan is set"})

	personas := personas("Ada", "Bo", "Cy")
	weighted, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: hub.SessionID(), Personas: personas, Agent: "Bo",
	})
	if err != nil {
		t.Fatal(err)
	}
	recencyOnly := agents.DefaultPromptBudget()
	recencyOnly.TotalTokens = 900
	recencyOnly.WRelevance = 0
	recencyOnly.WSalience = 0
	plain, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: hub.SessionID(), Personas: personas, Agent: "Bo",
		BudgetOverride: &recencyOnly,
	})
	if err != nil {
		t.Fatal(err)
	}

	if weighted.ReceivedAddressed.Total != 1 {
		t.Fatalf("addressed population = %+v, want 1", weighted.ReceivedAddressed)
	}
	if weighted.ReceivedAddressed.Recall != 1.0 {
		t.Fatalf("weighted selection dropped the relevant addressed event: %+v (missing %v)", weighted.ReceivedAddressed, weighted.ReceivedAddressed.Missing)
	}
	if plain.ReceivedAddressed.Recall != 0 {
		t.Fatalf("recency-only unexpectedly kept the old event: %+v", plain.ReceivedAddressed)
	}
	if weighted.Received.Total <= weighted.ReceivedAddressed.Total {
		t.Fatalf("fixture is not long: received total %d", weighted.Received.Total)
	}
}

func itoaStr(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// TestRecallProbeAddressedByNameFirstOrLast proves the probe's addressed
// classes match an agent by ANY name token, not just the full name.
// Realistic corridor dialogue addresses agents by a single name
// ("Christian —"), which the full-name-only matcher scored 0/0.
func TestRecallProbeAddressedByNameFirstOrLast(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "addressed fixture", Agents: []string{"Christian Stocker", "Andreas Babler"},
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
	// Babler whispers to Stocker, addressing him by FIRST name only.
	apply("Andreas Babler", types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Christian Stocker", Text: "Christian — the ÖVP will not accept that in public."})
	// A public message addressing Stocker by LAST name only.
	apply("Andreas Babler", types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "Stocker should weigh the consequences."})
	// An unrelated private note that names Stocker by no token.
	apply("Andreas Babler", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Christian Stocker", Text: "the weather in Vienna is grey"})

	personas := personas("Christian Stocker", "Andreas Babler")
	report, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: hub.SessionID(), Personas: personas, Agent: "Christian Stocker",
	})
	if err != nil {
		t.Fatal(err)
	}
	// The received whisper (first-name address) is the only received message
	// naming Stocker; the unaddressed note is excluded from the subset.
	if report.ReceivedAddressed.Total != 1 {
		t.Fatalf("received addressed = %+v, want 1 (first-name address must count)", report.ReceivedAddressed)
	}
	if report.ReceivedAddressed.Recall != 1.0 {
		t.Fatalf("received addressed recall = %+v, want 1.0", report.ReceivedAddressed)
	}
	// The public message addressed by last name counts as addressed.
	if report.PublicAddressed.Total != 1 {
		t.Fatalf("public addressed = %+v, want 1 (last-name address must count)", report.PublicAddressed)
	}
	// The full received set still holds both private messages.
	if report.Received.Total != 2 {
		t.Fatalf("received total = %+v, want 2", report.Received)
	}
}

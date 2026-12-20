package agents_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// Optional LLM scoring (behind the flag): the question identifies the
// message by its stream+seq reference and asks for the first sentence;
// the class is the deterministic verdict.
func TestRecallProbeLLMScoring(t *testing.T) {
	dir, sessionID := probeFixture(t)
	ctx := context.Background()
	personas := personas("Ada", "Bo")

	// Correct answer for the received whisper, UNKNOWN for the sent note.
	good := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{MatchOn: "what did Ada write to you?", Content: "probe-secret-alpha"},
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
			alphaOK = item.Class == "correct" && item.Present
		case strings.Contains(item.EventID, "note-sent-Ada"):
			betaOK = item.Class == "unknown"
		}
	}
	if !alphaOK || !betaOK {
		t.Fatalf("LLM scoring wrong: %+v", rep.LLM)
	}
	c := rep.LLMCounts
	if c.Items != 2 || c.Correct != 1 || c.Unknown != 1 || c.Wrong != 0 || c.Error != 0 || c.Agreement != 1 {
		t.Fatalf("counts = %+v, want items 2, correct 1, unknown 1, agreement 1 (the correct item's source is present)", c)
	}

	// Wrong answer: nothing correct.
	bad := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: "UNKNOWN"},
		llm.ScriptedResponse{Content: "UNKNOWN"},
	)
	rep2, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: sessionID, Personas: personas,
		Agent: "Bo", LLM: bad,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range rep2.LLM {
		if item.Class != "unknown" {
			t.Fatalf("scoring matched on UNKNOWN: %+v", item)
		}
	}
}

// failingLLM always errors: every item is class "error".
type failingLLM struct{}

func (failingLLM) Complete(ctx context.Context, sys, user string) (*llm.Result, error) {
	return nil, fmt.Errorf("backend down")
}
func (failingLLM) Capabilities() llm.Capabilities { return llm.Capabilities{UsageReporting: true} }
func (failingLLM) Config() llm.Config             { return llm.Config{Model: "fail", Temperature: 0.3} }

// Two messages from the SAME sender get DIFFERENT questions: the question
// carries the stream+seq reference the prompt line shows, so a repeat
// sender is unambiguous (issue #4).
func TestRecallProbeLLMQuestionsIdentifyMessage(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "repeat sender", Agents: []string{"Ada", "Bo"},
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
	apply("Ada", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: "first private line from Ada"})
	apply("Ada", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: "second private line from Ada"})

	var questions []string
	rec := &recordingLLM{answer: "first private line from Ada", questions: &questions}
	rep, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: hub.SessionID(), Personas: personas("Ada", "Bo"),
		Agent: "Bo", LLM: rec,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(questions) != 2 || questions[0] == questions[1] {
		t.Fatalf("questions not distinguished: %v", questions)
	}
	// Each question names the stream reference.
	for i, item := range rep.LLM {
		_ = item
		if !strings.Contains(questions[i], "private stream") {
			t.Fatalf("question %d lacks the stream reference: %q", i, questions[i])
		}
	}
	if rep.LLMCounts.Items != 2 || rep.LLMCounts.Correct != 1 || rep.LLMCounts.Wrong != 1 {
		t.Fatalf("counts = %+v, want 1 correct + 1 wrong (the scripted answer covers the first line only)", rep.LLMCounts)
	}
}

// recordingLLM records every question and always answers the same text.
type recordingLLM struct {
	answer    string
	questions *[]string
}

func (r *recordingLLM) Complete(ctx context.Context, sys, user string) (*llm.Result, error) {
	if i := strings.LastIndex(user, "Question: "); i >= 0 {
		*r.questions = append(*r.questions, user[i+len("Question: "):])
	}
	return &llm.Result{Content: r.answer, Model: "rec"}, nil
}
func (r *recordingLLM) Capabilities() llm.Capabilities { return llm.Capabilities{UsageReporting: true} }
func (r *recordingLLM) Config() llm.Config             { return llm.Config{Model: "rec", Temperature: 0.3} }

// The four classes are counted and their agreement with the offline
// presence check reported (issue #4).
func TestRecallProbeLLMClasses(t *testing.T) {
	dir, sessionID := probeFixture(t)
	ctx := context.Background()

	// Backend error -> error class.
	rep, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: sessionID, Personas: personas("Ada", "Bo"),
		Agent: "Bo", LLM: failingLLM{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.LLMCounts.Error != 2 || rep.LLMCounts.Items != 2 {
		t.Fatalf("counts = %+v, want 2 errors", rep.LLMCounts)
	}
	for _, item := range rep.LLM {
		if item.Class != "error" || !strings.HasPrefix(item.Answer, "ERROR:") {
			t.Fatalf("item = %+v, want an error class", item)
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

// Issue #2: under a binding budget the private section renders marked
// excerpts of the candidates that do not fit as full text; the report
// counts full / excerpt / missing per class (recall stays full-text
// only), and probing the same session twice is deterministic.
func TestRecallProbeExcerptFallback(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	pb := agents.DefaultPromptBudget()
	pb.TotalTokens = 2000
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "excerpt fixture", Agents: []string{"Ada", "Bo"},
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
	// One huge private note that cannot fit the private section as full
	// text under any order, two small ones that do, and public chatter
	// over its share (so the shares really are redistributed to private).
	apply("Ada", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: strings.Repeat("The generators plan is confirmed for tonight and the corridor should take note. ", 45)})
	apply("Ada", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: "short line one for the record"})
	apply("Ada", types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: "short line two for the record"})
	for i := 0; i < 3; i++ {
		apply("Bo", types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "Public position " + itoaStr(i) + ": " + strings.Repeat("the coalition needs a stable budget path through the winter. ", 12)})
	}

	opts := agents.ProbeOptions{
		DataDir: dir, SessionID: hub.SessionID(), Personas: personas("Ada", "Bo"),
		Agent: "Bo",
	}
	rep1, err := agents.RunProbe(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Received.Total != 3 {
		t.Fatalf("received total = %+v, want 3", rep1.Received)
	}
	acct := rep1.Received.Present + rep1.Received.Excerpt + len(rep1.Received.Missing)
	if acct != rep1.Received.Total {
		t.Fatalf("received accounting = %d full + %d excerpt + %d missing, want %d", rep1.Received.Present, rep1.Received.Excerpt, len(rep1.Received.Missing), rep1.Received.Total)
	}
	if rep1.Received.Excerpt < 1 {
		t.Fatalf("no excerpt rendered under a binding budget: %+v", rep1.Received)
	}
	if rep1.Received.Present < 1 {
		t.Fatalf("no full text rendered: %+v", rep1.Received)
	}
	if rep1.Received.Recall != float64(rep1.Received.Present)/3 {
		t.Fatalf("recall = %v, want the full-text-only ratio %v", rep1.Received.Recall, float64(rep1.Received.Present)/3)
	}

	// Determinism: the same inputs give identical prompt size and
	// identical breakdowns.
	rep2, err := agents.RunProbe(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	j1, _ := json.Marshal(rep1)
	j2, _ := json.Marshal(rep2)
	s1 := strings.ReplaceAll(string(j1), rep1.GeneratedAt.Format(time.RFC3339Nano), "")
	s2 := strings.ReplaceAll(string(j2), rep2.GeneratedAt.Format(time.RFC3339Nano), "")
	if s1 != s2 {
		t.Fatalf("probe not deterministic:\n%s\n%s", s1, s2)
	}
}

// -probe-total-tokens changes ONLY the total: the session's own shares
// and weights stay in force (issue #2).
func TestProbeTotalOverrideKeepsSessionShares(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	pb := agents.DefaultPromptBudget()
	pb.TotalTokens = 3000
	pb.PrivateShare = 0.44
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, SessionID: "", Topic: "share fixture", Agents: []string{"Ada", "Bo"},
		PrivateChannel: true, PromptBudget: pb,
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	rep, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: hub.SessionID(), Personas: personas("Ada", "Bo"),
		Agent: "Bo", TotalTokensOverride: 6000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Budget.TotalTokens != 6000 {
		t.Fatalf("budget total = %d, want the override 6000", rep.Budget.TotalTokens)
	}
	if rep.Budget.PrivateShare != 0.44 || rep.Budget.PublicShare != pb.PublicShare {
		t.Fatalf("session shares not kept: %+v", rep.Budget)
	}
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

// Gap 1: the probe reports WHERE the budget went, from the live cycle's
// own assembly code path (assembleUserPrompt), not a re-computation:
// fixed sections, new events and the four selection sections with
// demand / allocated / used / left over, and the numbers agree with each
// other.
func TestProbeBudgetBreakdown(t *testing.T) {
	dir, sessionID := probeFixture(t)
	ctx := context.Background()
	report, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: sessionID, Personas: personas("Ada", "Bo"),
		Agent: "Ada",
	})
	if err != nil {
		t.Fatal(err)
	}
	bd := report.BudgetBreakdown
	if bd == nil {
		t.Fatal("budget_breakdown missing from the report")
	}
	if bd.TotalTokens != report.Budget.TotalTokens || bd.TotalTokens <= 0 {
		t.Fatalf("total = %d, want the effective budget %d", bd.TotalTokens, report.Budget.TotalTokens)
	}
	if bd.SystemPrompt <= 0 || bd.FixedSections <= 0 || bd.Remainder < 0 {
		t.Fatalf("inconsistent head: %+v", bd)
	}
	// Every section: allocated >= full + excerpt, left over is what neither used.
	for name, sb := range map[string]agents.SectionBudget{
		"private": bd.Private, "public": bd.Public, "notes": bd.Notes, "carryover": bd.Carryover,
	} {
		if sb.Allocated < sb.FullText+sb.Excerpt {
			t.Fatalf("%s: allocated %d < used %d+%d", name, sb.Allocated, sb.FullText, sb.Excerpt)
		}
		if sb.LeftOver != sb.Allocated-sb.FullText-sb.Excerpt {
			t.Fatalf("%s: left over %d != allocated %d - used %d+%d", name, sb.LeftOver, sb.Allocated, sb.FullText, sb.Excerpt)
		}
		if sb.Demand < 0 {
			t.Fatalf("%s: negative demand %d", name, sb.Demand)
		}
	}
	// The fixture's private traffic is tiny: everything fits, so nothing
	// is missing and the private section used what it was allocated.
	if report.Received.Missing != nil || report.Sent.Missing != nil {
		t.Fatalf("fixture under budget must miss nothing: %+v %+v", report.Received, report.Sent)
	}
	if bd.Private.FullText <= 0 {
		t.Fatalf("private section rendered nothing: %+v", bd.Private)
	}
	// The report marshals with the documented keys (the artifact contract).
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"budget_breakdown", "system_prompt_tokens", "fixed_sections_tokens", "new_events_tokens", "remainder_tokens", "demand", "allocated", "full_text_used", "excerpt_used", "left_over", "unspent_tokens"} {
		if !strings.Contains(string(data), "\""+key+"\"") {
			t.Fatalf("report JSON lacks %q", key)
		}
	}
	// The unspent pool never exceeds the sum of the section leftovers
	// (gap 2's done-when compares it against the smallest unrendered
	// excerpt).
	leftovers := bd.Private.LeftOver + bd.Public.LeftOver + bd.Notes.LeftOver + bd.Carryover.LeftOver
	if bd.UnspentTokens > leftovers || bd.UnspentTokens < 0 {
		t.Fatalf("unspent = %d, want 0..%d", bd.UnspentTokens, leftovers)
	}
}

// Gap 5: agreement is judged against VISIBLE — full text OR an excerpt
// whose text contains the scored first sentence. A first sentence read
// correctly from an excerpt counts as agreement (the old full-text-only
// figure stays under fulltext_agreement).
func TestRecallProbeAgreementCountsExcerpts(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "excerpt agreement", Agents: []string{"Ada", "Bo"},
		PrivateChannel: true,
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("padding the message beyond the excerpt cut ", 300)
	d := types.Decision{
		DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
		SessionID: hub.SessionID(), AgentID: "Ada",
		Action: types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Bo", Text: "Alpha line is settled. " + long},
		Stage:  types.StageDecisionPersisted,
	}
	if _, err := hub.ApplyDecision(ctx, d); err != nil {
		t.Fatal(err)
	}
	// The model answers the first sentence of the message, which the
	// prompt carries only as a marked excerpt.
	scripted := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: "Alpha line is settled."},
	)
	rep, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: hub.SessionID(), Personas: personas("Ada", "Bo"),
		Agent: "Bo", LLM: scripted, TotalTokensOverride: 3000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Received.Excerpt != 1 {
		t.Fatalf("received = %+v, want the whisper rendered as an excerpt", rep.Received)
	}
	if len(rep.LLM) != 1 {
		t.Fatalf("LLM items = %d, want 1", len(rep.LLM))
	}
	c := rep.LLMCounts
	if c.Items != 1 || c.Correct != 1 {
		t.Fatalf("counts = %+v, want 1 correct item", c)
	}
	if c.Agreement != 1 {
		t.Fatalf("agreement = %d, want 1 (the first sentence was read from the excerpt)", c.Agreement)
	}
	if c.FullTextAgreement != 0 {
		t.Fatalf("fulltext_agreement = %d, want 0 (the full text is absent)", c.FullTextAgreement)
	}
}

package agents_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"corridor/agents"
	"corridor/llm"
	"corridor/types"
)

// goalTestBackend is a deterministic scripted backend for the goal tests:
// decide() sees the call number and the user prompt and picks the action.
type goalTestBackend struct {
	mu      sync.Mutex
	calls   int
	prompts []string
	decide  func(calls int, user string) string
}

func (b *goalTestBackend) Complete(ctx context.Context, system, user string) (*llm.Result, error) {
	b.mu.Lock()
	b.calls++
	n := b.calls
	b.prompts = append(b.prompts, user)
	b.mu.Unlock()
	content := b.decide(n, user)
	in := len(system)/4 + len(user)/4
	out := len(content) / 4
	return &llm.Result{Content: content, Usage: llm.Usage{InputTokens: in, OutputTokens: out}, Latency: time.Millisecond, Model: "goal-test"}, nil
}

func (b *goalTestBackend) Capabilities() llm.Capabilities {
	return llm.Capabilities{StructuredOutput: false, Streaming: false, UsageReporting: true}
}

func (b *goalTestBackend) Config() llm.Config { return llm.Config{Model: "goal-test"} }

func (b *goalTestBackend) CallCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func (b *goalTestBackend) Prompts() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.prompts...)
}

// decisionCalls2 counts the non-consolidation calls of a goalTestBackend.
func decisionCalls2(b *goalTestBackend) int {
	// The backend records every call; consolidation calls are only
	// excluded by inspecting prompts, which this backend does not keep —
	// goal sessions here produce no in-cycle consolidation (small
	// prompts), and the end pass runs after assertions matter.
	return b.CallCount()
}

const goalValueInPrompt = `decision = "ratified"`

func changeStateJSON(key, value string) string {
	b, _ := json.Marshal(types.Action{SchemaVersion: 1, Action: types.ActionChangeState, Key: key, Value: json.RawMessage(value)})
	return string(b)
}

func publicTexts(t *testing.T, r *agents.Runner) []string {
	t.Helper()
	evs, err := r.Hub().Observer().AllPublicEvents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.EventType == types.EventMessage {
			pl, _ := types.DecodeMessage(ev.Payload)
			out = append(out, pl.Text)
		}
	}
	return out
}

func stateEvents(t *testing.T, r *agents.Runner) []types.Event {
	t.Helper()
	evs, err := r.Hub().Observer().AllStateEvents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// TestGoalSessionEndsOnGoal: a session with a reached goal ends with the
// goal reason and COMPLETED; the state stays final afterwards.
func TestGoalSessionEndsOnGoal(t *testing.T) {
	dir := t.TempDir()
	zero := 0
	goal := types.GoalInput{
		Key: "decision", Equals: json.RawMessage(`"ratified"`),
		EndorsementsSpec: "1", ClosingTurns: &zero,
	}
	ada := &goalTestBackend{decide: func(calls int, user string) string {
		if strings.Contains(user, goalValueInPrompt) {
			return sayAction("closing from Ada")
		}
		return changeStateJSON("decision", `"ratified"`)
	}}
	bo := &goalTestBackend{decide: func(calls int, user string) string {
		if calls == 1 {
			return waitAction(60000) // settle into a sleep until the goal ends the session
		}
		if strings.Contains(user, goalValueInPrompt) {
			return sayAction("closing from Bo")
		}
		return waitAction(60000)
	}}
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo"},
		backends: map[string]llm.Backend{"Ada": ada, "Bo": bo},
		goal:     &goal,
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	st, reason := r.Hub().SessionStatus()
	if st != types.SessionCompleted {
		t.Fatalf("session = %s, want COMPLETED", st)
	}
	if reason != `goal: decision = "ratified" endorsed by 1` {
		t.Fatalf("end reason = %q", reason)
	}
	// The goal value was written exactly once; nothing changed after.
	if evs := stateEvents(t, r); len(evs) != 1 {
		t.Fatalf("state events = %d, want 1 (frozen after the goal)", len(evs))
	}
}

// TestGoalClosingTurns: with closing_turns (default 1) every non-terminal
// agent gets exactly one more decision cycle triggered by the goal event;
// a change_state in a closing turn is rejected centrally and the agent's
// repair loop recovers with a say.
func TestGoalClosingTurns(t *testing.T) {
	dir := t.TempDir()
	goal := types.GoalInput{
		Key: "decision", Equals: json.RawMessage(`"ratified"`),
		EndorsementsSpec: "1", // closing_turns: default 1
	}
	var adaMu sync.Mutex
	adaClosingAttempts := 0
	adaSaid := false
	ada := &goalTestBackend{decide: func(calls int, user string) string {
		adaMu.Lock()
		defer adaMu.Unlock()
		if strings.Contains(user, goalValueInPrompt) {
			if adaSaid {
				return waitAction(60000) // the closing line is said exactly once
			}
			adaClosingAttempts++
			if adaClosingAttempts == 1 {
				// First closing attempt: a change_state the world must
				// reject centrally; the repair loop produces the say.
				return changeStateJSON("decision", `"other"`)
			}
			adaSaid = true
			return sayAction("closing from Ada")
		}
		return changeStateJSON("decision", `"ratified"`)
	}}
	boMu := sync.Mutex{}
	boSaid := false
	bo := &goalTestBackend{decide: func(calls int, user string) string {
		boMu.Lock()
		defer boMu.Unlock()
		if strings.Contains(user, goalValueInPrompt) {
			if boSaid {
				return waitAction(60000)
			}
			boSaid = true
			return sayAction("closing from Bo")
		}
		return waitAction(60000)
	}}
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo"},
		backends: map[string]llm.Backend{"Ada": ada, "Bo": bo},
		goal:     &goal,
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	st, reason := r.Hub().SessionStatus()
	if st != types.SessionCompleted || reason != `goal: decision = "ratified" endorsed by 1` {
		t.Fatalf("session = %s (%q)", st, reason)
	}
	// Both agents spoke their closing line.
	texts := publicTexts(t, r)
	seen := map[string]bool{}
	for _, tx := range texts {
		seen[tx] = true
	}
	if !seen["closing from Ada"] || !seen["closing from Bo"] {
		t.Fatalf("closing lines missing: %v", texts)
	}
	// The rejected change_state in the closing turn was NOT applied:
	// exactly one state event (the goal value itself).
	if evs := stateEvents(t, r); len(evs) != 1 {
		t.Fatalf("state events = %d, want 1 (closing-turn change_state rejected)", len(evs))
	}
	// Ada's goal-triggered closing cycle carries the repair: the first
	// attempt (change_state) was rejected centrally, the second said the
	// closing line — and the decision cites the goal_reached event.
	records := readDecisionRecords(t, dir, r.SessionID(), "Ada")
	var closing *types.Decision
	for i := range records {
		rec := &records[i]
		if rec.Action.Action == types.ActionSay && containsID(rec.TriggerEvents, "evt_goal_reached_1") {
			closing = rec
			break
		}
	}
	if closing == nil || closing.Validation == nil || closing.Validation.Attempts < 2 {
		for i := range records {
			t.Logf("Ada record %d: action=%s text=%q val=%+v triggers=%v", i, records[i].Action.Action, records[i].Action.Text, records[i].Validation, records[i].TriggerEvents)
		}
		t.Fatalf("no repaired goal-triggered closing decision for Ada")
	}
}

func containsID(ids []string, id string) bool {
	for _, s := range ids {
		if s == id {
			return true
		}
	}
	return false
}

// TestGoalBudgetFirstReason: a cap that ends the session first produces
// the budget reason plus the goal status.
func TestGoalBudgetFirstReason(t *testing.T) {
	dir := t.TempDir()
	goal := types.GoalInput{
		Key:              "decision",
		OneOf:            []json.RawMessage{json.RawMessage(`"a"`), json.RawMessage(`"b"`)},
		EndorsementsSpec: "all", // 3 of 3: never reached in this scenario
	}
	mk := func() *goalTestBackend {
		return &goalTestBackend{decide: func(calls int, user string) string {
			return waitAction(0) // consecutive cycles until the cap binds
		}}
	}
	ada, bo, cy := mk(), mk(), mk()
	r := newRunner(t, dir, testRunnerOpts{
		agents:      []string{"Ada", "Bo", "Cy"},
		backends:    map[string]llm.Backend{"Ada": ada, "Bo": bo, "Cy": cy},
		maxLLMCalls: 4,
		goal:        &goal,
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	st, reason := r.Hub().SessionStatus()
	if st != types.SessionCompleted {
		t.Fatalf("session = %s", st)
	}
	if !strings.HasPrefix(reason, "budget:") {
		t.Fatalf("reason = %q, want the budget reason", reason)
	}
	if !strings.Contains(reason, "(goal not reached: 0 of 3 endorsements)") {
		t.Fatalf("reason lacks the goal status: %q", reason)
	}
	if total := decisionCalls2(ada) + decisionCalls2(bo) + decisionCalls2(cy); total > 4 {
		t.Fatalf("calls = %d, cap was 4", total)
	}
}

// TestGoalCrashResumeCompletes: a crash between goal_reached and
// COMPLETED completes on restart — without a second goal_reached event.
func TestGoalCrashResumeCompletes(t *testing.T) {
	dir := t.TempDir()
	zero := 0
	goal := types.GoalInput{
		Key: "decision", Equals: json.RawMessage(`"ratified"`),
		EndorsementsSpec: "1", ClosingTurns: &zero,
	}
	ada1 := &goalTestBackend{decide: func(calls int, user string) string {
		return changeStateJSON("decision", `"ratified"`)
	}}
	var crashOnce sync.Once
	var crashErr = errSimulated
	fault := func(point string) error {
		if point == "after_apply" {
			var err error
			crashOnce.Do(func() { err = crashErr })
			return err
		}
		return nil
	}
	r1 := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo"},
		backends: map[string]llm.Backend{"Ada": ada1, "Bo": waitForeverBackend()},
		goal:     &goal,
		fault:    fault,
	})
	if err := runWithTimeout(t, r1, 30*time.Second); err == nil {
		t.Fatal("expected the simulated crash to surface from Run")
	}
	sessionID := r1.SessionID()
	// Durable: the goal value and the goal_reached event.
	if evs := stateEvents(t, r1); len(evs) != 1 {
		t.Fatalf("state events after crash = %d, want 1", len(evs))
	}
	if n := goalEventCount(t, r1); n != 1 {
		t.Fatalf("goal_reached events after crash = %d, want 1", n)
	}

	// Restart: the stored goal already holds — straight to the ending
	// sequence, no second event.
	ada2 := waitForeverBackend()
	r2 := newRunner(t, dir, testRunnerOpts{
		agents:    []string{"Ada", "Bo"},
		backends:  map[string]llm.Backend{"Ada": ada2, "Bo": waitForeverBackend()},
		sessionID: sessionID,
	})
	if err := runWithTimeout(t, r2, 30*time.Second); err != nil {
		t.Fatalf("resumed Run: %v", err)
	}
	st, reason := r2.Hub().SessionStatus()
	if st != types.SessionCompleted {
		t.Fatalf("resumed session = %s, want COMPLETED", st)
	}
	if reason != `goal: decision = "ratified" endorsed by 1` {
		t.Fatalf("resumed end reason = %q", reason)
	}
	if n := goalEventCount(t, r2); n != 1 {
		t.Fatalf("goal_reached events after resume = %d, want 1 (idempotent)", n)
	}
}

var errSimulated = context.Canceled // any error works as the crash marker

func waitForeverBackend() *goalTestBackend {
	return &goalTestBackend{decide: func(calls int, user string) string {
		return waitAction(60000)
	}}
}

func goalEventCount(t *testing.T, r *agents.Runner) int {
	t.Helper()
	evs, err := r.Hub().Observer().AllInterventionEvents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if types.IsGoalEventType(ev.EventType) {
			n++
		}
	}
	return n
}

// TestGoalPromptSection: the visible goal is a fixed prompt section —
// condition in plain words, the endorsement mechanics only when
// endorsements > 1, and the current progress. A hidden goal leaves no
// trace in any prompt.
func TestGoalPromptSection(t *testing.T) {
	dir := t.TempDir()
	zero := 0
	goal := types.GoalInput{
		Key:              "decision",
		OneOf:            []json.RawMessage{json.RawMessage(`"province"`), json.RawMessage(`"all-at-once"`)},
		EndorsementsSpec: "all",
		ClosingTurns:     &zero,
	}
	ada := waitForeverBackend()
	bo := waitForeverBackend()
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo"},
		backends: map[string]llm.Backend{"Ada": ada, "Bo": bo},
		goal:     &goal,
	})
	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(context.Background()) }()
	waitFor(t, 15*time.Second, "first prompts", func() bool { return ada.CallCount() >= 1 })
	time.Sleep(100 * time.Millisecond) // let Bo's first cycle land
	r.RequestShutdown()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("shutdown hung")
	}
	prompts := append(ada.Prompts(), bo.Prompts()...)
	found := false
	for _, p := range prompts {
		if strings.Contains(p, "## Session goal") {
			found = true
			if !strings.Contains(p, "The session ends when `decision` is one of [\"province\", \"all-at-once\"] and 2 participants have endorsed the same value by setting `decision/endorse/<your name>`. Setting your own endorsement key is how you support an outcome.") {
				t.Errorf("condition sentence missing or wrong:\n%s", p)
			}
			if !strings.Contains(p, "Tally: no endorsements yet.") {
				t.Errorf("tally line missing:\n%s", p)
			}
			if !strings.Contains(p, "[ratified]") {
				t.Errorf("goal section not labelled ratified")
			}
			break
		}
	}
	if !found {
		t.Fatal("no prompt contains the Session goal section")
	}
}

// The visible simple form: the section is present, the mechanics are not.
func TestGoalPromptSimpleForm(t *testing.T) {
	dir := t.TempDir()
	zero := 0
	goal := types.GoalInput{Key: "decision", Equals: json.RawMessage(`"ratified"`), EndorsementsSpec: "1", ClosingTurns: &zero}
	ada := waitForeverBackend()
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo"},
		backends: map[string]llm.Backend{"Ada": ada, "Bo": waitForeverBackend()},
		goal:     &goal,
	})
	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(context.Background()) }()
	waitFor(t, 15*time.Second, "first prompt", func() bool { return ada.CallCount() >= 1 })
	r.RequestShutdown()
	<-runDone
	prompts := ada.Prompts()
	if len(prompts) == 0 || !strings.Contains(prompts[0], "## Session goal") {
		t.Fatal("simple-form goal section missing")
	}
	if !strings.Contains(prompts[0], "The session ends when `decision` equals \"ratified\".") {
		t.Fatalf("simple-form sentence missing:\n%s", prompts[0])
	}
	if strings.Contains(prompts[0], "/endorse/") {
		t.Fatalf("simple form mentions the endorsement mechanics:\n%s", prompts[0])
	}
}

// visible: false: no section and no mention of the endorsement mechanics
// anywhere in the prompt.
func TestGoalPromptInvisible(t *testing.T) {
	dir := t.TempDir()
	vis := false
	zero := 0
	goal := types.GoalInput{Key: "decision", Exists: true, EndorsementsSpec: "1", Visible: &vis, ClosingTurns: &zero}
	ada := waitForeverBackend()
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo"},
		backends: map[string]llm.Backend{"Ada": ada, "Bo": waitForeverBackend()},
		goal:     &goal,
	})
	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(context.Background()) }()
	waitFor(t, 15*time.Second, "first prompt", func() bool { return ada.CallCount() >= 1 })
	r.RequestShutdown()
	<-runDone
	for _, p := range ada.Prompts() {
		if strings.Contains(p, "Session goal") || strings.Contains(p, "/endorse/") || strings.Contains(strings.ToLower(p), "endors") {
			t.Fatalf("hidden goal left a trace in the prompt:\n%s", p)
		}
	}
}

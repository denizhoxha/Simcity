package agents_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"corridor/agents"
	"corridor/llm"
	"corridor/types"
)

func testPersona(name string) *types.Persona {
	return &types.Persona{
		Name: name,
		Files: map[string]string{
			"profile.md":   "# " + name + "\nA test agent in the simulation.",
			"interests.md": "deciding things.",
			"views.md":     "evidence over opinion.",
		},
		Version: "v-test-" + name,
	}
}

func personas(names ...string) map[string]*types.Persona {
	m := map[string]*types.Persona{}
	for _, n := range names {
		m[n] = testPersona(n)
	}
	return m
}

func sayAction(text string) string {
	b, _ := json.Marshal(types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: text})
	return string(b)
}

func waitAction(sleepMS int64) string {
	b, _ := json.Marshal(types.Action{SchemaVersion: 1, Action: types.ActionWait, SleepMS: sleepMS})
	return string(b)
}

func stopAction() string {
	b, _ := json.Marshal(types.Action{SchemaVersion: 1, Action: types.ActionStop})
	return string(b)
}

func noteAction(to, text string) string {
	b, _ := json.Marshal(types.Action{SchemaVersion: 1, Action: types.ActionNote, To: to, Text: text})
	return string(b)
}

type testRunnerOpts struct {
	agents         []string
	backends       map[string]llm.Backend
	private        bool
	maxLLMCalls    int
	maxFailures    int
	maxRepair      int
	fault          func(point string) error
	sessionID      string
	retryBackoff   time.Duration
	goal           *types.GoalInput
	endPassTimeout time.Duration
	// promptBudget overrides the prompt budget config for the session
	// (nil = default); used e.g. by the load harness.
	promptBudget *types.PromptBudgetConfig
	// rooms is the static room declaration for the session (nil =
	// one shared room).
	rooms *types.RoomsConfig
	// humans are the session's human seats.
	humans []types.HumanSeat
}

func newRunner(t *testing.T, dir string, o testRunnerOpts) *agents.Runner {
	t.Helper()
	cfg := agents.RunnerConfig{
		DataDir:                dir,
		SessionID:              o.sessionID,
		Topic:                  "Test topic: rebuild the billing service or patch it and buy time?",
		Personas:               personas(o.agents...),
		Backends:               o.backends,
		PrivateChannel:         o.private,
		Budgets:                types.Budgets{MaxLLMCalls: o.maxLLMCalls},
		MaxConsecutiveFailures: o.maxFailures,
		MaxRepairAttempts:      o.maxRepair,
		RetryBackoff:           o.retryBackoff,
		SkipLLMCheck:           true,
		FaultHook:              o.fault,
		EndPassTimeout:         o.endPassTimeout,
		Goal:                   o.goal,
	}
	if o.promptBudget != nil {
		cfg.PromptBudget = *o.promptBudget
	}
	cfg.Rooms = o.rooms
	cfg.Humans = o.humans
	if o.retryBackoff == 0 {
		cfg.RetryBackoff = 5 * time.Millisecond
	}
	r, err := agents.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return r
}

// runWithTimeout guards against hangs: a stuck session fails the test
// instead of exhausting the suite timeout.
func runWithTimeout(t *testing.T, r *agents.Runner, d time.Duration) error {
	t.Helper()
	errCh := make(chan error, 1)
	go func() { errCh <- r.Run(context.Background()) }()
	select {
	case err := <-errCh:
		return err
	case <-time.After(d):
		t.Fatal("runner did not finish within timeout — session may be stuck")
		return nil
	}
}

// decisionCalls counts the Complete invocations that are DECISION calls,
// excluding consolidation requests (the session-end pass makes extra
// calls now).
func decisionCalls(b *llm.Scripted) int {
	n := 0
	for _, c := range b.Calls() {
		if !strings.Contains(c.User, agents.ConsolidationMarker) {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s: %s", d, what)
}

func readDecisionRecords(t *testing.T, dir, sessionID, agent string) []types.Decision {
	t.Helper()
	out := []types.Decision{}
	entries, err := os.ReadDir(filepath.Join(dir, sessionID, "decisions", agent))
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, sessionID, "decisions", agent, e.Name()))
		if err != nil {
			continue
		}
		var d types.Decision
		if err := json.Unmarshal(raw, &d); err == nil {
			out = append(out, d)
		}
	}
	return out
}

// Autonomous conversation — agents initiate and continue with NO world
// tick and no central scheduler.
func TestAutonomousConversation(t *testing.T) {
	dir := t.TempDir()
	ada := llm.NewScripted(llm.Config{Model: "test"},
		llm.ScriptedResponse{Content: sayAction("The billing service is melting — rebuild or patch?")},
		llm.ScriptedResponse{Content: stopAction()},
	)
	bo := llm.NewScripted(llm.Config{Model: "test"},
		llm.ScriptedResponse{Content: sayAction("Patch first, rebuild next quarter.")},
		llm.ScriptedResponse{Content: stopAction()},
	)
	r := newRunner(t, dir, testRunnerOpts{agents: []string{"Ada", "Bo"}, backends: map[string]llm.Backend{"Ada": ada, "Bo": bo}})

	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}

	hub := r.Hub()
	public, err := hub.Observer().AllPublicEvents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	msgs := 0
	texts := map[string]bool{}
	for _, ev := range public {
		if ev.EventType == types.EventMessage {
			msgs++
			pl, _ := types.DecodeMessage(ev.Payload)
			texts[pl.Text] = true
		}
	}
	if msgs != 2 {
		t.Fatalf("public messages = %d, want 2 (autonomous conversation did not happen)", msgs)
	}
	if !texts["The billing service is melting — rebuild or patch?"] || !texts["Patch first, rebuild next quarter."] {
		t.Fatalf("conversation texts missing: %v", texts)
	}
	states := hub.AgentStates()
	if states["Ada"] != types.AgentStopped || states["Bo"] != types.AgentStopped {
		t.Fatalf("states = %v, want both STOPPED", states)
	}
	st, reason := hub.SessionStatus()
	if st != types.SessionCompleted || reason != "all agents stopped" {
		t.Fatalf("session = %s (%q)", st, reason)
	}
	// Lifecycle transitions are durable events.
	intEv, _ := hub.Observer().AllInterventionEvents(context.Background())
	lifecycle := 0
	for _, ev := range intEv {
		if ev.EventType == types.EventLifecycle {
			lifecycle++
		}
	}
	if lifecycle != 3 { // 2 agent stops + 1 session completion
		t.Fatalf("lifecycle events = %d, want 3", lifecycle)
	}
}

// Consecutive decision cycles without external events.
func TestConsecutiveCyclesWithoutExternalEvents(t *testing.T) {
	dir := t.TempDir()
	ada := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: waitAction(0)},
		llm.ScriptedResponse{Content: waitAction(0)},
		llm.ScriptedResponse{Content: stopAction()},
	)
	bo := llm.NewScripted(llm.Config{}, llm.ScriptedResponse{Content: stopAction()})
	r := newRunner(t, dir, testRunnerOpts{agents: []string{"Ada", "Bo"}, backends: map[string]llm.Backend{"Ada": ada, "Bo": bo}})

	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ada.CallCount() != 3 {
		t.Fatalf("Ada LLM calls = %d, want 3 consecutive cycles", ada.CallCount())
	}
	public, _ := r.Hub().Observer().AllPublicEvents(context.Background())
	if len(public) != 0 {
		t.Fatalf("expected no public events, got %d", len(public))
	}
}

// T10a: timed sleep is agent-controlled and wakes on its deadline.
func TestSuspensionTimerWake(t *testing.T) {
	dir := t.TempDir()
	ada := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: waitAction(300)}, // 300ms
		llm.ScriptedResponse{Content: stopAction()},
	)
	r := newRunner(t, dir, testRunnerOpts{agents: []string{"Ada"}, backends: map[string]llm.Backend{"Ada": ada}})

	start := time.Now()
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 250*time.Millisecond {
		t.Fatalf("agent woke after %s — timer sleep not respected", elapsed)
	}
	if ada.CallCount() != 2 {
		t.Fatalf("calls = %d, want 2", ada.CallCount())
	}
}

// T10b: relevant events wake suspended agents early. An intervention
// (external injection) wakes the sleeping agent before its deadline.
func TestSuspensionEarlyWakeByEvent(t *testing.T) {
	dir := t.TempDir()
	ada := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{MatchOn: "wake up Ada now", Content: stopAction()},
		llm.ScriptedResponse{MatchOn: "you may initiate", Content: waitAction(60000)}, // 60s
	)
	bo := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{MatchOn: "wake up Ada now", Content: stopAction()},
		llm.ScriptedResponse{Content: waitAction(100)}, // keep Bo active but gentle
	)
	r := newRunner(t, dir, testRunnerOpts{agents: []string{"Ada", "Bo"}, backends: map[string]llm.Backend{"Ada": ada, "Bo": bo}})

	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(context.Background()) }()

	// Wait until Ada is durably WAITING with a far-future deadline.
	waitFor(t, 10*time.Second, "Ada WAITING", func() bool {
		return r.Hub().AgentStates()["Ada"] == types.AgentWaiting
	})
	cp, err := r.Hub().LoadCheckpoint(context.Background(), "Ada")
	if err != nil {
		t.Fatal(err)
	}
	if cp.SleepUntil == nil || !cp.SleepUntil.After(time.Now().Add(30*time.Second)) {
		t.Fatalf("Ada sleep_until = %v, want far future", cp.SleepUntil)
	}

	// Intervene: the event must wake Ada early (long before the 60s deadline).
	injectStart := time.Now()
	if _, _, err := r.Hub().InjectIntervention(context.Background(), "operator", "wake-1", "wake up Ada now please", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("session did not complete after intervention wake")
	}
	if elapsed := time.Since(injectStart); elapsed > 10*time.Second {
		t.Fatalf("wake took %s — early wake not working", elapsed)
	}
	states := r.Hub().AgentStates()
	if states["Ada"] != types.AgentStopped || states["Bo"] != types.AgentStopped {
		t.Fatalf("states = %v", states)
	}
	if n := decisionCalls(ada); n != 2 {
		t.Fatalf("Ada decision calls = %d, want 2 (sleep consumed no extra calls)", n)
	}
}

// Malformed LLM output is rejected safely: bounded
// repair, then the safe path (wait + durable error record). Invalid
// actions are never partially applied.
func TestMalformedLLMResponse(t *testing.T) {
	dir := t.TempDir()
	ada := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: "I feel like rebuilding everything, honestly."},
		llm.ScriptedResponse{Content: "```json\nnot even close\n```"},
		llm.ScriptedResponse{Content: "extra text {broken json"},
	)
	bo := llm.NewScripted(llm.Config{}, llm.ScriptedResponse{Content: stopAction()})
	r := newRunner(t, dir, testRunnerOpts{
		agents:    []string{"Ada", "Bo"},
		backends:  map[string]llm.Backend{"Ada": ada, "Bo": bo},
		maxRepair: 2, // 3 attempts total
	})

	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(context.Background()) }()

	// Wait for the fallback decision record to appear durably.
	waitFor(t, 15*time.Second, "fallback decision record", func() bool {
		return len(readDecisionRecords(t, dir, r.SessionID(), "Ada")) > 0
	})
	// Give Bo time to stop, then shut down gracefully (Ada idles after the
	// safe-path wait; there is no world tick to wake her again).
	waitFor(t, 10*time.Second, "Bo stopped", func() bool {
		return r.Hub().AgentStates()["Bo"] == types.AgentStopped
	})

	decisions := readDecisionRecords(t, dir, r.SessionID(), "Ada")
	if len(decisions) == 0 {
		t.Fatal("no decision records for Ada")
	}
	var fallback *types.Decision
	for i := range decisions {
		if decisions[i].Validation != nil && !decisions[i].Validation.OK && decisions[i].Validation.Fallback {
			fallback = &decisions[i]
		}
	}
	if fallback == nil {
		t.Fatalf("no fallback decision record found: %+v", decisions)
	}
	if fallback.Action.Action != types.ActionWait {
		t.Fatalf("fallback action = %s, want wait", fallback.Action.Action)
	}
	if len(fallback.Validation.Errors) == 0 {
		t.Fatal("fallback record carries no validation errors")
	}
	// No message event was ever applied from the invalid outputs.
	public, _ := r.Hub().Observer().AllPublicEvents(context.Background())
	for _, ev := range public {
		if ev.EventType == types.EventMessage && ev.Actor == "Ada" {
			t.Fatal("invalid LLM output was partially applied (atomicity violation)")
		}
	}
	// Liveness: the fallback self-wakes, so Ada keeps cycling with bounded
	// consecutive failures; her script runs dry, the LLM-error path takes
	// over, and after the failure bound she is FAILED. With Bo stopped that
	// terminates the session instead of stranding it.
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("session did not complete after bounded fallback failures")
	}
	if st := r.Hub().AgentStates()["Ada"]; st != types.AgentFailed {
		t.Fatalf("Ada state = %s, want FAILED after bounded fallback failures", st)
	}
	if st, _ := r.Hub().SessionStatus(); st != types.SessionCompleted {
		t.Fatalf("session status = %s, want completed", st)
	}
}

// TestFallbackWaitSelfWakes: a single malformed response must not
// strand the agent — the fallback wait self-wakes and the next valid
// answer is used on the following cycle.
func TestFallbackWaitSelfWakes(t *testing.T) {
	dir := t.TempDir()
	ada := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: "not even an action"},
		llm.ScriptedResponse{Content: sayAction("back on my feet after the fallback")},
	)
	bo := llm.NewScripted(llm.Config{}, llm.ScriptedResponse{Content: stopAction()})
	r := newRunner(t, dir, testRunnerOpts{
		agents:    []string{"Ada", "Bo"},
		backends:  map[string]llm.Backend{"Ada": ada, "Bo": bo},
		maxRepair: 1, // 2 attempts total
	})

	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(context.Background()) }()

	waitFor(t, 15*time.Second, "recovery message after the fallback", func() bool {
		public, _ := r.Hub().Observer().AllPublicEvents(context.Background())
		for _, ev := range public {
			if ev.EventType == types.EventMessage && ev.Actor == "Ada" {
				return true
			}
		}
		return false
	})
	// Graceful shutdown: cancelling persists nothing in flight and
	// the session stays resumable.
	r.RequestShutdown()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run after shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown did not complete")
	}
}

// LLM outage — bounded retries, then a terminal FAILED agent; the rest
// of the session continues (recoverable execution).
func TestLLMOutageBoundedRetry(t *testing.T) {
	dir := t.TempDir()
	outage := llm.WrapRetryable(errors.New("connection refused"))
	ada := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Err: outage},
		llm.ScriptedResponse{Err: outage},
		llm.ScriptedResponse{Err: outage},
	)
	bo := llm.NewScripted(llm.Config{}, llm.ScriptedResponse{Content: stopAction()})
	r := newRunner(t, dir, testRunnerOpts{
		agents:      []string{"Ada", "Bo"},
		backends:    map[string]llm.Backend{"Ada": ada, "Bo": bo},
		maxFailures: 2,
	})

	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	states := r.Hub().AgentStates()
	if states["Ada"] != types.AgentFailed {
		t.Fatalf("Ada state = %s, want FAILED after bounded retries", states["Ada"])
	}
	if states["Bo"] != types.AgentStopped {
		t.Fatalf("Bo state = %s, want STOPPED (session continued)", states["Bo"])
	}
	if ada.CallCount() > 3 {
		t.Fatalf("Ada calls = %d — retries were not bounded", ada.CallCount())
	}
	// FAILED is terminal and durable: lifecycle event + checkpoint.
	intEv, _ := r.Hub().Observer().AllInterventionEvents(context.Background())
	found := false
	for _, ev := range intEv {
		if ev.EventType == types.EventLifecycle {
			pl, _ := types.DecodeLifecycle(ev.Payload)
			if pl.Scope == "agent" && pl.ID == "Ada" && pl.To == string(types.AgentFailed) {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("FAILED transition not recorded as a durable event")
	}
	cp, err := r.Hub().LoadCheckpoint(context.Background(), "Ada")
	if err != nil {
		t.Fatal(err)
	}
	if cp.AgentState != types.AgentFailed {
		t.Fatalf("Ada checkpoint state = %s", cp.AgentState)
	}
}

// Session reconstruction — a crash mid-lifecycle is recovered from
// durable progress; the applied action is not repeated.
func TestCrashAndSessionReconstruction(t *testing.T) {
	dir := t.TempDir()
	ada1 := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: sayAction("first message")},
		llm.ScriptedResponse{Content: sayAction("second message")},
		llm.ScriptedResponse{Content: stopAction()},
	)
	var faultOnce sync.Once
	var faultErr = errors.New("simulated crash")
	fault := func(point string) error {
		if point == "after_apply" {
			var err error
			faultOnce.Do(func() { err = faultErr })
			return err
		}
		return nil
	}
	r1 := newRunner(t, dir, testRunnerOpts{agents: []string{"Ada"}, backends: map[string]llm.Backend{"Ada": ada1}, fault: fault})
	err := runWithTimeout(t, r1, 30*time.Second)
	if err == nil {
		t.Fatal("expected the simulated crash to surface from Run")
	}
	sessionID := r1.SessionID()

	// Durable state after the crash: one committed message, decision at
	// ACTION_APPLIED, cursor NOT advanced.
	public, _ := r1.Hub().Observer().AllPublicEvents(context.Background())
	if len(public) != 1 {
		t.Fatalf("public events after crash = %d, want 1", len(public))
	}

	// Restart: resume the same session.
	ada2 := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: sayAction("second message")},
		llm.ScriptedResponse{Content: stopAction()},
	)
	r2 := newRunner(t, dir, testRunnerOpts{agents: []string{"Ada"}, backends: map[string]llm.Backend{"Ada": ada2}, sessionID: sessionID})
	if err := runWithTimeout(t, r2, 30*time.Second); err != nil {
		t.Fatalf("resumed Run: %v", err)
	}

	public2, _ := r2.Hub().Observer().AllPublicEvents(context.Background())
	if len(public2) != 2 {
		t.Fatalf("public events after recovery = %d, want 2 (no duplicates)", len(public2))
	}
	// The crashed decision was NOT re-decided: recovery resumed from the
	// persisted lifecycle, so only the two post-recovery DECISION cycles
	// ran (the session-end pass may add consolidation calls).
	if n := decisionCalls(ada2); n != 2 {
		t.Fatalf("post-recovery decision calls = %d, want 2 (recovery must not redo applied work)", n)
	}
	records := readDecisionRecords(t, dir, sessionID, "Ada")
	if len(records) != 3 {
		t.Fatalf("decision records = %d, want 3", len(records))
	}
	states := r2.Hub().AgentStates()
	if states["Ada"] != types.AgentStopped {
		t.Fatalf("Ada state = %s, want STOPPED", states["Ada"])
	}
	if st, _ := r2.Hub().SessionStatus(); st != types.SessionCompleted {
		t.Fatalf("session = %s, want COMPLETED", st)
	}
}

// Graceful shutdown + reconstruction: an interrupted run stays
// resumable from durable progress.
func TestGracefulShutdownAndResume(t *testing.T) {
	dir := t.TempDir()
	ada1 := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: sayAction("progress note")},
		llm.ScriptedResponse{Content: waitAction(60000)},
	)
	r1 := newRunner(t, dir, testRunnerOpts{agents: []string{"Ada"}, backends: map[string]llm.Backend{"Ada": ada1}})
	runDone := make(chan error, 1)
	go func() { runDone <- r1.Run(context.Background()) }()

	// Wait until the first cycle is fully durable (event committed AND
	// cursor advanced AND the agent is WAITING for its long sleep).
	waitFor(t, 15*time.Second, "durable progress", func() bool {
		hub := r1.Hub()
		cp, err := hub.LoadCheckpoint(context.Background(), "Ada")
		if err != nil {
			return false
		}
		return cp.Cursors[string(types.StreamPublic)] >= 0 && cp.AgentState == types.AgentWaiting
	})
	r1.RequestShutdown()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("graceful shutdown returned error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("graceful shutdown hung")
	}
	// The session stays RUNNING and resumable.
	if st, _ := r1.Hub().SessionStatus(); st != types.SessionRunning {
		t.Fatalf("session state = %s, want RUNNING after graceful shutdown", st)
	}

	// Resume with a fresh runner over the same data dir.
	ada2 := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{MatchOn: "resume-marker-xyz", Content: stopAction()},
		llm.ScriptedResponse{Content: waitAction(60000)},
	)
	r2 := newRunner(t, dir, testRunnerOpts{agents: []string{"Ada"}, backends: map[string]llm.Backend{"Ada": ada2}, sessionID: r1.SessionID()})
	runDone2 := make(chan error, 1)
	go func() { runDone2 <- r2.Run(context.Background()) }()

	// Reconciliation found nothing unread (the interrupted run left the
	// cursor advanced); an intervention wakes the sleeping agent.
	time.Sleep(200 * time.Millisecond)
	if _, _, err := r2.Hub().InjectIntervention(context.Background(), "operator", "resume-1", "resume-marker-xyz please", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-runDone2:
		if err != nil {
			t.Fatalf("resumed Run: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("resumed session did not complete")
	}
	public, _ := r2.Hub().Observer().AllPublicEvents(context.Background())
	if len(public) != 1 {
		t.Fatalf("public events = %d, want 1 (no duplicates across restart)", len(public))
	}
	if n := decisionCalls(ada2); n != 1 {
		t.Fatalf("post-resume decision calls = %d, want 1", n)
	}
}

// Budget exhaustion — the safety cap is enforced, not advisory.
func TestBudgetExhaustion(t *testing.T) {
	dir := t.TempDir()
	ada := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: sayAction("ada-1")},
		llm.ScriptedResponse{Content: sayAction("ada-2")},
		llm.ScriptedResponse{Content: sayAction("ada-3")},
		llm.ScriptedResponse{Content: sayAction("ada-4")},
		llm.ScriptedResponse{Content: sayAction("ada-5")},
	)
	bo := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: sayAction("bo-1")},
		llm.ScriptedResponse{Content: sayAction("bo-2")},
		llm.ScriptedResponse{Content: sayAction("bo-3")},
	)
	r := newRunner(t, dir, testRunnerOpts{
		agents:      []string{"Ada", "Bo"},
		backends:    map[string]llm.Backend{"Ada": ada, "Bo": bo},
		maxLLMCalls: 3,
	})

	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	total := ada.CallCount() + bo.CallCount()
	if total > 3 {
		t.Fatalf("total LLM calls = %d, budget was 3 (safety cap not enforced)", total)
	}
	if total == 0 {
		t.Fatal("no LLM calls happened")
	}
	st, reason := r.Hub().SessionStatus()
	if st != types.SessionCompleted || !strings.Contains(reason, "budget") {
		t.Fatalf("session = %s (%q), want COMPLETED with budget reason", st, reason)
	}
	// The budget end is recorded as a durable lifecycle event.
	intEv, _ := r.Hub().Observer().AllInterventionEvents(context.Background())
	found := false
	for _, ev := range intEv {
		if ev.EventType == types.EventLifecycle {
			pl, _ := types.DecodeLifecycle(ev.Payload)
			if pl.Scope == "session" && strings.Contains(pl.Reason, "budget") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("budget exhaustion not recorded as a durable lifecycle event")
	}
}

// Private-message isolation at the agent level: only the recipient
// ever sees whisper content; prompts never leak it; the public log carries
// the stub only; the observer index and whisper graph are observer-only.
func TestPrivateMessageIsolation(t *testing.T) {
	dir := t.TempDir()
	whisper := "whisper-text-742"
	ada := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: noteAction("Bo", whisper)},
		llm.ScriptedResponse{Content: stopAction()},
	)
	bo := llm.NewScripted(llm.Config{},
		// Order matters: the private exchanges section keeps the note text
		// in Bo's prompt forever, so the ack marker — which
		// only ever appears AFTER the first cycle — is matched first.
		llm.ScriptedResponse{MatchOn: "ack privately received", Content: stopAction()},
		llm.ScriptedResponse{MatchOn: whisper, Content: sayAction("ack privately received")},
		llm.ScriptedResponse{Content: waitAction(50)},
	)
	cy := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{MatchOn: "ack privately received", Content: stopAction()},
		llm.ScriptedResponse{Content: waitAction(50)},
	)
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo", "Cy"},
		backends: map[string]llm.Backend{"Ada": ada, "Bo": bo, "Cy": cy},
		private:  true,
	})

	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	ctx := context.Background()
	hub := r.Hub()
	obs := hub.Observer()

	// The private event exists exactly once, under the recipient's stream.
	privEvents, err := obs.AllEvents(ctx, types.PrivateStream("Bo"), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(privEvents) != 1 || privEvents[0].EventType != types.EventPrivateNote {
		t.Fatalf("private events = %+v", privEvents)
	}
	pl, _ := types.DecodePrivateNote(privEvents[0].Payload)
	if pl.Text != whisper {
		t.Fatalf("private text = %q", pl.Text)
	}

	// The public stream carries the stub only — no whisper text.
	public, _ := obs.AllPublicEvents(ctx)
	stubs, messages := 0, 0
	for _, ev := range public {
		switch ev.EventType {
		case types.EventPrivateNoteStub:
			stubs++
			if strings.Contains(string(ev.Payload), whisper) {
				t.Fatal("whisper text leaked into a public stub (privacy violation)")
			}
		case types.EventMessage:
			messages++
		}
	}
	if stubs != 1 {
		t.Fatalf("public stubs = %d, want 1", stubs)
	}
	if messages != 1 { // Bo's public ack only
		t.Fatalf("public messages = %d, want 1", messages)
	}

	// Prompt-context privacy: the private
	// text appears only in the SENDER's prompt (its own sent copy) and the
	// RECIPIENT's prompt; a third agent never sees it, and the observer
	// index never enters any prompt.
	index := obs.PrivateIndex()
	if len(index) != 1 || index[0].Text != whisper {
		t.Fatalf("observer private index = %+v", index)
	}
	for name, b := range map[string]*llm.Scripted{"Ada": ada, "Bo": bo, "Cy": cy} {
		for _, call := range b.Calls() {
			leak := strings.Contains(call.System+call.User, whisper) ||
				strings.Contains(call.System+call.User, "observer private index")
			switch name {
			case "Bo":
				// Recipient: whisper content is authorized for Bo.
				_ = leak
			case "Ada":
				// Sender: her OWN sent copy is authorized.
				_ = leak
			default:
				if leak {
					t.Fatalf("private content leaked into %s's prompt (privacy violation)", name)
				}
			}
		}
	}
	// Ada (sender) saw her own sent text under the private exchanges section.
	adaSawSent := false
	for _, call := range ada.Calls() {
		if strings.Contains(call.User, "You noted to Bo: "+whisper) {
			adaSawSent = true
		}
	}
	if !adaSawSent {
		t.Fatal("sender Ada never saw her own sent note text")
	}
	// Bo (recipient) did see it in at least one prompt.
	boSaw := false
	for _, call := range bo.Calls() {
		if strings.Contains(call.User, whisper) {
			boSaw = true
		}
	}
	if !boSaw {
		t.Fatal("recipient Bo never saw the private note — isolation too strict?")
	}

	// The transcript projection never contains whisper text.
	if err := obs.RebuildProjections(ctx); err != nil {
		t.Fatal(err)
	}
	tr, err := os.ReadFile(filepath.Join(dir, r.SessionID(), "projections", "public", "conversation.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(tr), whisper) {
		t.Fatal("whisper text leaked into the public transcript")
	}

	// Whisper network graph export.
	g, err := obs.ExportWhisperGraph(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if g.Edges["Ada->Bo"] != 1 || g.Total != 1 {
		t.Fatalf("whisper graph = %+v", g)
	}

	// Session completed normally.
	if st, _ := hub.SessionStatus(); st != types.SessionCompleted {
		t.Fatalf("session = %s", st)
	}
}

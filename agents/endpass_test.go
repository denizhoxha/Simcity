package agents_test

import (
	"context"
	"encoding/json"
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

// Issue #3: the session-end pass is alive and visible. These tests use a
// tiny explicit runner config so budgets, the end-pass reserve and the
// carryover opt-in can be set directly.

func newEndPassRunner(t *testing.T, dir string, backends map[string]llm.Backend, mutate func(*agents.RunnerConfig)) *agents.Runner {
	t.Helper()
	cfg := agents.RunnerConfig{
		DataDir:                dir,
		Topic:                  "end pass test",
		Personas:               personas("Ada", "Bo"),
		Backends:               backends,
		PrivateChannel:         true,
		PromptBudget:           agents.DefaultPromptBudget(),
		SkipLLMCheck:           true,
		RetryBackoff:           5 * time.Millisecond,
		MaxRepairAttempts:      2,
		MaxConsecutiveFailures: 3,
	}
	// No in-cycle consolidation trigger: the end pass is the only source.
	pb := cfg.PromptBudget
	pb.ConsolidateAbove = 1_000_000
	cfg.PromptBudget = pb
	if mutate != nil {
		mutate(&cfg)
	}
	r, err := agents.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return r
}

func readMetricsArtifact(t *testing.T, dir, sessionID string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, sessionID, "artifacts", "metrics.json"))
	if err != nil {
		t.Fatalf("metrics.json missing: %v", err)
	}
	var snap map[string]any
	if err := json.Unmarshal(data, &snap); err != nil {
		t.Fatal(err)
	}
	return snap
}

// All agents STOPPED -> the pass still runs for every non-FAILED agent,
// writes a note when there is unconsolidated input, and the FINAL
// metrics.json shows the end-pass counters and the carryover count.
func TestEndPassRunsForStoppedAgents(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{decisions: []string{sayAction("wrap up"), stopAction()}, summary: "the phase is decided"}
	bo := &consolFake{decisions: []string{sayAction("agreed"), stopAction()}, summary: "corridor settled"}
	off := 0
	r := newEndPassRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, func(c *agents.RunnerConfig) {
		c.Carryover = true
		c.EndPassReserve = &off
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	snap := r.MetricsSnapshot()
	if snap.EndPassRan != 2 {
		t.Fatalf("end_pass_ran = %d, want 2 (STOPPED agents get the pass)", snap.EndPassRan)
	}
	if len(memoryEntries(t, r, "Ada")) == 0 || len(memoryEntries(t, r, "Bo")) == 0 {
		t.Fatal("the end pass wrote no note for a stopped agent")
	}
	// The metrics artifact on disk is written AFTER the pass, so it shows
	// the pass outcomes and the carryover count (issue #3).
	onDisk := readMetricsArtifact(t, dir, r.SessionID())
	if got, ok := onDisk["end_pass_ran"].(float64); !ok || int(got) != 2 {
		t.Fatalf("metrics.json end_pass_ran = %v, want 2", onDisk["end_pass_ran"])
	}
	if got, ok := onDisk["carryover_entries_appended"].(float64); !ok || int(got) != 2 {
		t.Fatalf("metrics.json carryover_entries_appended = %v, want 2", onDisk["carryover_entries_appended"])
	}
	for _, agent := range []string{"Ada", "Bo"} {
		entries, err := r.Hub().ListCarryover(context.Background(), agent)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("%s carryover entries = %d, want 1", agent, len(entries))
		}
	}
}

// Calls exhausted with NO reserve -> the pass is skipped and counted,
// with ZERO backend calls (never silent, never over budget).
func TestEndPassBudgetRefusedWithoutReserve(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{decisions: []string{sayAction("ada-1"), sayAction("ada-2")}}
	bo := &consolFake{decisions: []string{stopAction()}}
	off := 0
	r := newEndPassRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, func(c *agents.RunnerConfig) {
		c.Budgets = types.Budgets{MaxLLMCalls: 2}
		c.EndPassReserve = &off
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	snap := r.MetricsSnapshot()
	if snap.EndPassSkippedBudget != 2 {
		t.Fatalf("end_pass_skipped_budget = %d, want 2", snap.EndPassSkippedBudget)
	}
	if cons, _ := ada.counts(); cons != 0 {
		t.Fatalf("the refused pass made %d backend consolidation calls, want 0", cons)
	}
	calls, _, _ := r.Hub().BudgetUsage()
	if calls > 2 {
		t.Fatalf("budget calls = %d, over the limit 2", calls)
	}
}

// With the reserve on, decision calls stop early and the end pass uses
// the reserve: the pass runs and the total stays within the limit.
func TestEndPassReserveKeepsTotalWithinLimit(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{decisions: []string{sayAction("ada-1"), waitAction(60000)}, summary: "s"}
	bo := &consolFake{decisions: []string{stopAction()}, summary: "s"}
	// EndPassReserve nil -> automatic (gap 4): one call per agent, but
	// never more than floor(4/4) = 1 — the cap binds, so one agent is
	// served and the other is counted as skipped_budget.
	r := newEndPassRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, func(c *agents.RunnerConfig) {
		c.Budgets = types.Budgets{MaxLLMCalls: 4}
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	snap := r.MetricsSnapshot()
	total := snap.LLMCalls + snap.MemoryConsolidations
	if total > 4 {
		t.Fatalf("total LLM calls = %d, over the limit 4", total)
	}
	if snap.EndPassRan != 1 || snap.EndPassSkippedBudget != 1 {
		t.Fatalf("end passes: ran=%d skipped=%d, want 1/1 (reserve is floor(4/4)=1)", snap.EndPassRan, snap.EndPassSkippedBudget)
	}
	if total != 4 {
		t.Fatalf("total LLM calls = %d, want 4 (3 decisions + 1 reserve call)", total)
	}
}

// A consolidation error must not skip the carryover write: the carryover
// comes from existing notes and needs no model call.
func TestEndPassErrorStillWritesCarryover(t *testing.T) {
	dir := t.TempDir()
	// tinyBudget: the in-cycle trigger fires and creates a note (call 1);
	// every later consolidation (including the end pass) is garbage.
	ada := &consolFake{
		decisions:  []string{sayAction("one"), sayAction("two"), waitAction(60000)},
		summary:    "an early lesson",
		junkAfterN: 1,
	}
	bo := &consolFake{decisions: []string{stopAction()}, summary: "s"}
	pb := tinyBudget(5)
	off := 0
	r := newEndPassRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, func(c *agents.RunnerConfig) {
		c.Carryover = true
		c.PromptBudget = pb
		c.EndPassReserve = &off
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	entries := memoryEntries(t, r, "Ada")
	if len(entries) == 0 {
		t.Fatal("no memory entry from the in-cycle consolidation")
	}
	snap := r.MetricsSnapshot()
	if snap.EndPassFailed == 0 {
		t.Fatal("the failing end-pass consolidation was not counted")
	}
	carry, err := r.Hub().ListCarryover(context.Background(), "Ada")
	if err != nil {
		t.Fatal(err)
	}
	if len(carry) != 1 {
		t.Fatalf("Ada carryover entries = %d, want 1 despite the consolidation error", len(carry))
	}
	if carry[0].Summary != entries[0].Summary {
		t.Fatalf("carryover %q != the existing note %q", carry[0].Summary, entries[0].Summary)
	}
	onDisk := readMetricsArtifact(t, dir, r.SessionID())
	if got, ok := onDisk["carryover_entries_appended"].(float64); !ok || int(got) < 1 {
		t.Fatalf("metrics.json carryover_entries_appended = %v, want >= 1", onDisk["carryover_entries_appended"])
	}
}

// blockingFake answers decisions but blocks consolidation calls until its
// context is cancelled — a per-agent timeout must count and move on.
type blockingFake struct {
	mu      sync.Mutex
	blocked int
	decided int
}

func (b *blockingFake) Complete(ctx context.Context, system, user string) (*llm.Result, error) {
	if strings.Contains(user, agents.ConsolidationMarker) {
		<-ctx.Done()
		b.mu.Lock()
		b.blocked++
		b.mu.Unlock()
		return nil, ctx.Err()
	}
	b.mu.Lock()
	b.decided++
	content := sayAction("kick off")
	if b.decided >= 2 {
		content = stopAction()
	}
	b.mu.Unlock()
	return &llm.Result{Content: content, Usage: llm.Usage{InputTokens: 1, OutputTokens: 1}, Model: "blk"}, nil
}
func (b *blockingFake) Capabilities() llm.Capabilities { return llm.Capabilities{UsageReporting: true} }
func (b *blockingFake) Config() llm.Config             { return llm.Config{Model: "blk", Temperature: 0.3} }

func TestEndPassTimeoutCounted(t *testing.T) {
	dir := t.TempDir()
	ada := &blockingFake{}
	bo := &blockingFake{}
	r := newEndPassRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, func(c *agents.RunnerConfig) {
		c.EndPassTimeout = 100 * time.Millisecond
		c.EndPassReserve = new(int) // reserve 0 is off; set a real reserve so the pass may start
		*c.EndPassReserve = 2
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	snap := r.MetricsSnapshot()
	if snap.EndPassTimeout != 2 {
		t.Fatalf("end_pass_timeout = %d, want 2 (both agents time out, session still finalizes)", snap.EndPassTimeout)
	}
	if st, _ := r.Hub().SessionStatus(); st != types.SessionCompleted {
		t.Fatalf("session = %s; a timeout must not block finalization", st)
	}
}

// countingBackend wraps a backend and counts every Complete call, so a
// test can prove the TOTAL call count never exceeds the session cap.
type countingBackend struct {
	inner llm.Backend
	n     int
	mu    sync.Mutex
}

func (b *countingBackend) Complete(ctx context.Context, system, user string) (*llm.Result, error) {
	b.mu.Lock()
	b.n++
	b.mu.Unlock()
	return b.inner.Complete(ctx, system, user)
}

func (b *countingBackend) Capabilities() llm.Capabilities { return b.inner.Capabilities() }
func (b *countingBackend) Config() llm.Config             { return b.inner.Config() }
func (b *countingBackend) calls() int                     { b.mu.Lock(); defer b.mu.Unlock(); return b.n }

// Gap 4: the automatic reserve is one call per agent (two with
// carryover), never more than a quarter of the call budget, minimum 1
// when a limit is set.
func TestEndPassReserveCap(t *testing.T) {
	cases := []struct {
		agents      int
		carryover   bool
		maxLLMCalls int
		want        int
	}{
		{7, true, 30, 7},   // 14 capped to floor(30/4) = 7
		{7, false, 100, 7}, // base 7 < cap 25
		{3, true, 8, 2},    // 6 capped to floor(8/4) = 2
		{1, false, 2, 1},   // floor(2/4) = 0 -> minimum 1
		{7, true, 0, 14},   // no cap: the uncapped base
	}
	for _, c := range cases {
		if got := agents.EndPassReserve(c.agents, c.carryover, c.maxLLMCalls); got != c.want {
			t.Errorf("EndPassReserve(%d, %v, %d) = %d, want %d", c.agents, c.carryover, c.maxLLMCalls, got, c.want)
		}
	}
}

// Gap 4: 7 agents, a 30-call limit and carryover on -> the automatic
// reserve is 7 (quarter of the cap, floor(30/4)); the TOTAL call count
// stays at or below 30 and every agent is served.
func TestEndPassReserveSevenAgentsLimit30(t *testing.T) {
	dir := t.TempDir()
	names := []string{"A1", "A2", "A3", "A4", "A5", "A6", "A7"}
	backends := map[string]llm.Backend{}
	for _, n := range names {
		backends[n] = &consolFake{
			decisions: []string{sayAction("the cabinet settled the wave list"), stopAction()},
			summary:   "the wave list is settled for the record",
		}
	}
	pb := agents.DefaultPromptBudget()
	pb.ConsolidateAbove = 1_000_000 // no in-cycle consolidation: the end pass is the only source
	cfg := agents.RunnerConfig{
		DataDir:           dir,
		Topic:             "reserve fixture",
		Personas:          personas(names...),
		Backends:          backends,
		PrivateChannel:    true,
		Carryover:         true,
		PromptBudget:      pb,
		SkipLLMCheck:      true,
		RetryBackoff:      5 * time.Millisecond,
		MaxRepairAttempts: 3,
		Budgets:           types.Budgets{MaxLLMCalls: 30},
	}
	r, err := agents.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if err := runWithTimeout(t, r, 60*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	snap := r.MetricsSnapshot()
	calls, _, _ := r.Hub().BudgetUsage()
	if calls > 30 {
		t.Fatalf("total LLM calls = %d, want at most 30", calls)
	}
	if snap.EndPassRan != 7 {
		t.Fatalf("end_pass_ran = %d, want 7 (14 decisions leave the reserve untouched)", snap.EndPassRan)
	}
	if snap.CarryoverEntriesAppended != 7 {
		t.Fatalf("carryover_entries_appended = %d, want 7", snap.CarryoverEntriesAppended)
	}
}

// Gap 4: when the cap BINDS, the small reserve is what the end pass may
// still use: decisions stop a quarter early, agents are served in a
// fixed (name) order and the rest are counted as end_pass_skipped_budget.
func TestEndPassReserveBindingCap(t *testing.T) {
	dir := t.TempDir()
	names := []string{"A1", "A2", "A3", "A4", "A5", "A6", "A7"}
	backends := map[string]llm.Backend{}
	for _, n := range names {
		backends[n] = &consolFake{
			decisions: []string{sayAction("the cabinet settled the wave list"), waitAction(60_000)},
			summary:   "the wave list is settled for the record",
		}
	}
	pb := agents.DefaultPromptBudget()
	pb.ConsolidateAbove = 1_000_000
	cfg := agents.RunnerConfig{
		DataDir:           dir,
		Topic:             "binding cap fixture",
		Personas:          personas(names...),
		Backends:          backends,
		PrivateChannel:    true,
		Carryover:         true,
		PromptBudget:      pb,
		SkipLLMCheck:      true,
		RetryBackoff:      5 * time.Millisecond,
		MaxRepairAttempts: 3,
		Budgets:           types.Budgets{MaxLLMCalls: 12},
	}
	r, err := agents.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if err := runWithTimeout(t, r, 60*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	snap := r.MetricsSnapshot()
	calls, _, _ := r.Hub().BudgetUsage()
	if calls > 12 {
		t.Fatalf("total LLM calls = %d, want at most 12", calls)
	}
	if calls != 12 {
		t.Fatalf("total LLM calls = %d, want 12 (9 decisions + 3 reserve calls)", calls)
	}
	if snap.EndPassSkippedBudget < 1 {
		t.Fatalf("end_pass_skipped_budget = %d, want >= 1 (the reserve cannot serve all 14 end-pass steps)", snap.EndPassSkippedBudget)
	}
	if snap.EndPassRan+snap.EndPassSkippedBudget != 7 {
		t.Fatalf("end passes: ran=%d skipped=%d, want the 7 agents accounted for", snap.EndPassRan, snap.EndPassSkippedBudget)
	}
}

// Gap 4: an INVALID end-pass answer causes exactly ONE backend call for
// that step (no repair retry); the fallback path is used.
func TestEndPassInvalidAnswerSingleAttempt(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{
		decisions:   []string{sayAction("wrap up"), stopAction()},
		provMode:    3, // garbage consolidation answers
		distillJunk: true,
	}
	bo := &consolFake{decisions: []string{sayAction("agreed"), stopAction()}, summary: "corridor settled"}
	r := newEndPassRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, func(c *agents.RunnerConfig) {
		c.Carryover = true
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ada.consCalls != 1 {
		t.Fatalf("end-pass consolidation backend calls = %d, want exactly 1 (no repair retry at the end pass)", ada.consCalls)
	}
	snap := r.MetricsSnapshot()
	if snap.EndPassFailed != 1 {
		t.Fatalf("end_pass_failed = %d, want 1 (Ada's invalid answer)", snap.EndPassFailed)
	}
	// The fallback still wrote Ada's carryover from... nothing: Ada has no
	// note, so nothing to carry. Bo distilled normally.
	if snap.CarryoverEntriesAppended != 1 {
		t.Fatalf("carryover_entries_appended = %d, want 1 (only Bo has a note)", snap.CarryoverEntriesAppended)
	}
}

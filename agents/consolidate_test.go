package agents_test

import (
	"context"
	"encoding/json"
	"fmt"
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

// consolFake is a deterministic backend that serves decision responses
// sequentially and answers consolidation requests (recognised by the
// ConsolidationMarker) with a configurable provenance mode.
type consolFake struct {
	mu         sync.Mutex
	decisions  []string
	prompts    []string // decision-path user prompts, in order
	dseq       int
	consCalls  int
	provMode   int // 0 echo valid ids; 1 fake event id; 2 memory id; 3 garbage
	summary    string
	inputChars int
}

const (
	provEcho   = 0
	provFakeID = 1
	provMemID  = 2
	provJunk   = 3
)

func (f *consolFake) Complete(ctx context.Context, system, user string) (*llm.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Contains(user, agents.ConsolidationMarker) {
		f.consCalls++
		f.inputChars += len(user)
		var ids []string
		for _, line := range strings.Split(user, "\n") {
			if i := strings.Index(line, "- id="); i >= 0 {
				rest := line[i+len("- id="):]
				if j := strings.Index(rest, " "); j > 0 {
					ids = append(ids, rest[:j])
				}
			}
		}
		content := ""
		switch f.provMode {
		case provFakeID:
			content = `{"summary":"x","provenance":["evt_does_not_exist_123"]}`
		case provMemID:
			content = `{"summary":"x","provenance":["mem_some_other_note"]}`
		case provJunk:
			content = "definitely not json"
		default:
			resp := struct {
				Summary    string   `json:"summary"`
				Provenance []string `json:"provenance"`
			}{Summary: f.summary, Provenance: ids}
			b, _ := json.Marshal(resp)
			content = string(b)
		}
		return &llm.Result{Content: content, Usage: llm.Usage{InputTokens: len(user) / 4, OutputTokens: len(content) / 4}, Latency: time.Millisecond, Model: "fake"}, nil
	}
	if f.dseq >= len(f.decisions) {
		return nil, llm.WrapFatal(fmt.Errorf("consolFake: decision responses exhausted"))
	}
	content := f.decisions[f.dseq]
	f.dseq++
	f.prompts = append(f.prompts, user)
	return &llm.Result{Content: content, Usage: llm.Usage{InputTokens: len(user) / 4, OutputTokens: len(content) / 4}, Latency: time.Millisecond, Model: "fake"}, nil
}

func (f *consolFake) Capabilities() llm.Capabilities {
	return llm.Capabilities{UsageReporting: true}
}
func (f *consolFake) Config() llm.Config { return llm.Config{Model: "fake", Temperature: 0.3} }
func (f *consolFake) counts() (cons, dec int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.consCalls, f.dseq
}
func (f *consolFake) decisionPrompts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.prompts...)
}

// tinyBudget makes section overflow near-certain: the total is smaller
// than the fixed sections, so nothing fits in the share sections and
// every cycle with at least one event reports overflow above the
// threshold.
func tinyBudget(consolidateAbove int) types.PromptBudgetConfig {
	pb := agents.DefaultPromptBudget()
	pb.TotalTokens = 300
	pb.ConsolidateAbove = consolidateAbove
	pb.ConsolidateMaxInput = 2000
	return pb
}

func newConsolRunner(t *testing.T, dir string, backends map[string]llm.Backend, pb types.PromptBudgetConfig, fault func(string) error) *agents.Runner {
	t.Helper()
	cfg := agents.RunnerConfig{
		DataDir:                dir,
		Topic:                  "consolidation test",
		Personas:               personas("Ada", "Bo"),
		Backends:               backends,
		PrivateChannel:         true,
		PromptBudget:           pb,
		SkipLLMCheck:           true,
		RetryBackoff:           5 * time.Millisecond,
		MaxRepairAttempts:      2,
		MaxConsecutiveFailures: 3,
		FaultHook:              fault,
	}
	r, err := agents.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return r
}

func memoryEntries(t *testing.T, r *agents.Runner, agent string) []types.MemoryEntry {
	t.Helper()
	entries, err := r.Hub().Observer().Memories(context.Background(), agent)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// The trigger fires only above the configured threshold, at most one
// consolidation call per cycle, entries are appended with real provenance
// readable by the owning agent, and consolidation is reported separately
// from decision calls (R5.6).
func TestConsolidationTriggerAndAccounting(t *testing.T) {
	dir := t.TempDir()
	const summary = "The corridor decided the phase; the plan is recorded."
	ada := &consolFake{decisions: []string{sayAction("first"), sayAction("second"), waitAction(60000)}, summary: summary}
	bo := &consolFake{decisions: []string{waitAction(60000)}}
	r := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, tinyBudget(5), nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	ctx := context.Background()

	cons, dec := ada.counts()
	if cons == 0 {
		t.Fatal("consolidation never triggered despite overflow above the threshold")
	}
	if cons > dec {
		t.Fatalf("consolidation calls (%d) exceed decision calls (%d): more than one per cycle?", cons, dec)
	}
	entries := memoryEntries(t, r, "Ada")
	if len(entries) == 0 {
		t.Fatal("no memory entries stored")
	}
	for _, e := range entries {
		if e.Origin != types.OriginInferred {
			t.Fatalf("entry origin = %q, want inferred", e.Origin)
		}
		if len(e.Provenance) == 0 {
			t.Fatal("entry without provenance")
		}
		if e.Consolidation.PromptVersion != agents.ConsolidationPromptVersion {
			t.Fatalf("consolidation meta = %+v", e.Consolidation)
		}
	}
	// The stored index is on disk under <session>/memory/<agent>/.
	if _, err := os.Stat(filepath.Join(dir, r.SessionID(), "memory", "Ada", "index.jsonl")); err != nil {
		t.Fatalf("memory index missing: %v", err)
	}
	// Resume cursors recorded in the checkpoint (R4.3).
	cp, err := r.Hub().LoadCheckpoint(ctx, "Ada")
	if err != nil {
		t.Fatal(err)
	}
	if len(cp.MemoryCursors) == 0 {
		t.Fatal("checkpoint has no memory cursors")
	}
	// Metrics: consolidation reported separately from decision calls.
	snap := r.MetricsSnapshot()
	if snap.MemoryConsolidations != cons {
		t.Fatalf("memory_consolidations = %d, consolidation calls = %d", snap.MemoryConsolidations, cons)
	}
	if snap.MemoryEntriesTotal != len(entries) {
		t.Fatalf("memory_entries_total = %d, entries = %d", snap.MemoryEntriesTotal, len(entries))
	}
	if snap.ConsolidationTokens <= 0 {
		t.Fatal("consolidation_tokens not reported")
	}
	if _, boDec := bo.counts(); snap.LLMCalls != dec+boDec {
		t.Fatalf("llm_calls = %d; want decision calls only (%d ada + %d bo)", snap.LLMCalls, dec, boDec)
	}

	// Trigger, accounting and index/cursor facts are asserted above; the
	// notes-section rendering gets its own test with a budget where the
	// notes share fits (tinyBudget leaves every share at zero).
}

// With a budget where the notes share fits, the consolidated note renders
// in the owning agent's later prompt under "## Your own notes (may be
// wrong)" with the [inferred] label — and never in another agent's prompt.
func TestConsolidatedNotesRenderInPrompt(t *testing.T) {
	dir := t.TempDir()
	const summary = "The corridor decided the phase; the plan is recorded."
	pb := agents.DefaultPromptBudget()
	pb.TotalTokens = 700
	pb.ConsolidateAbove = 5
	pb.PrivateShare = 0.3
	pb.PublicShare = 0.1
	pb.NotesShare = 0.5
	pb.CarryoverShare = 0.1
	ada := &consolFake{decisions: []string{sayAction("first"), sayAction("second"), waitAction(60000)}, summary: summary}
	bo := &consolFake{decisions: []string{sayAction("ack"), waitAction(60000)}}
	r := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, pb, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(memoryEntries(t, r, "Ada")) == 0 {
		t.Fatal("no entries consolidated")
	}
	adaSawNotes := false
	for _, p := range ada.decisionPrompts() {
		if strings.Contains(p, "## Your own notes (may be wrong)") && strings.Contains(p, "[inferred]") && strings.Contains(p, summary) {
			adaSawNotes = true
		}
	}
	if !adaSawNotes {
		t.Fatal("Ada's later prompts never rendered the consolidated note")
	}
	for _, p := range bo.decisionPrompts() {
		if strings.Contains(p, summary) || strings.Contains(p, "[inferred]") {
			t.Fatal("Bo's prompt contains Ada's consolidated note (R2.7 violation)")
		}
	}
}

// Below the threshold, consolidation never fires.
func TestConsolidationBelowThresholdSilent(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{decisions: []string{sayAction("hello"), stopAction()}}
	bo := &consolFake{decisions: []string{stopAction()}}
	pb := agents.DefaultPromptBudget() // full budget: no overflow
	pb.ConsolidateAbove = 1_000_000
	r := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, pb, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	cons, _ := ada.counts()
	if cons != 0 {
		t.Fatalf("consolidation fired %d times below the threshold", cons)
	}
	if entries := memoryEntries(t, r, "Ada"); len(entries) != 0 {
		t.Fatalf("entries stored without a trigger: %+v", entries)
	}
}

// Invalid consolidation responses are bounded by the repair limit, then
// skipped with an error record; the decision call still proceeds and the
// session completes. Provenance must cite real authorized events, never
// another memory.
func TestConsolidationInvalidProvenanceBounded(t *testing.T) {
	for _, mode := range []int{provFakeID, provMemID, provJunk} {
		t.Run(fmt.Sprintf("mode%d", mode), func(t *testing.T) {
			dir := t.TempDir()
			ada := &consolFake{decisions: []string{sayAction("proceed"), sayAction("again"), stopAction()}, provMode: mode, summary: "s"}
			bo := &consolFake{decisions: []string{stopAction()}}
			r := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, tinyBudget(5), nil)
			if err := runWithTimeout(t, r, 30*time.Second); err != nil {
				t.Fatalf("Run: %v", err)
			}
			cons, dec := ada.counts()
			if cons == 0 || dec < 2 {
				t.Fatalf("decision did not proceed past consolidation: cons=%d dec=%d", cons, dec)
			}
			if cons > dec*(2+1) { // bounded repair: at most MaxRepairAttempts+1 per cycle
				t.Fatalf("consolidation calls %d unbounded vs decisions %d", cons, dec)
			}
			if entries := memoryEntries(t, r, "Ada"); len(entries) != 0 {
				t.Fatalf("invalid entries stored: %+v", entries)
			}
			errData, err := os.ReadFile(filepath.Join(dir, r.SessionID(), "artifacts", "consolidation_errors.jsonl"))
			if err != nil {
				t.Fatalf("no consolidation error record: %v", err)
			}
			if !strings.Contains(string(errData), "skipped") {
				t.Fatalf("error record content: %s", errData)
			}
			if st, _ := r.Hub().SessionStatus(); st != types.SessionCompleted {
				t.Fatalf("session = %s; the decision call must still proceed", st)
			}
		})
	}
}

// Crash between the entry append and the cursor advance: resume REUSES
// the stored entry (never regenerates) and does not duplicate it.
func TestConsolidationCrashResumeReusesEntry(t *testing.T) {
	dir := t.TempDir()
	const summary = "Crash-reuse summary."
	pb := tinyBudget(5)

	ada1 := &consolFake{decisions: []string{sayAction("one"), sayAction("two")}, summary: summary}
	fault := func(point string) error {
		if point == "after_consolidation_entry" {
			return fmt.Errorf("simulated crash")
		}
		return nil
	}
	r1 := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada1, "Bo": &consolFake{decisions: []string{waitAction(60000)}}}, pb, fault)
	if err := runWithTimeout(t, r1, 30*time.Second); err == nil {
		t.Fatal("run1 should have crashed")
	}
	entries := memoryEntries(t, r1, "Ada")
	if len(entries) != 1 {
		t.Fatalf("run1 entries = %d, want 1 (durable before the crash)", len(entries))
	}
	cons1, _ := ada1.counts()
	if cons1 == 0 {
		t.Fatal("run1 never consolidated")
	}

	// Resume: a fresh runner over the same data dir.
	ada2 := &consolFake{decisions: []string{stopAction()}, summary: summary}
	r2 := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada2, "Bo": &consolFake{decisions: []string{waitAction(60000)}}}, pb, nil)
	if err := runWithTimeout(t, r2, 30*time.Second); err != nil {
		t.Fatalf("run2: %v", err)
	}
	cons2, _ := ada2.counts()
	if cons2 != 0 {
		t.Fatalf("run2 regenerated %d consolidation(s); stored entries must be reused", cons2)
	}
	entries = memoryEntries(t, r2, "Ada")
	if len(entries) != 1 {
		t.Fatalf("entries after resume = %d, want exactly 1 (no duplicate)", len(entries))
	}
	// And the cursor advanced, so the window is now consolidated.
	cp, err := r2.Hub().LoadCheckpoint(context.Background(), "Ada")
	if err != nil {
		t.Fatal(err)
	}
	if len(cp.MemoryCursors) == 0 {
		t.Fatal("memory cursors not advanced after reuse")
	}
}

// The session-end pass appends one entry per non-terminal agent even
// when no in-cycle trigger fired, and the session is marked terminal
// only after it (metrics.json and the memory entry both exist with the
// COMPLETED session). Bo stops (terminal) so the session can end while
// Ada is WAITING.
func TestSessionEndConsolidationPass(t *testing.T) {
	dir := t.TempDir()
	const summary = "Session-end note: the phase is decided."
	pb := agents.DefaultPromptBudget()
	pb.ConsolidateAbove = 1_000_000 // no in-cycle trigger possible
	ada := &consolFake{decisions: []string{sayAction("wrap up"), waitAction(60000)}, summary: summary}
	bo := &consolFake{decisions: []string{stopAction()}}
	r := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, pb, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if st, _ := r.Hub().SessionStatus(); st != types.SessionCompleted {
		t.Fatalf("session = %s, want COMPLETED", st)
	}
	cons, _ := ada.counts()
	if cons == 0 {
		t.Fatal("session-end consolidation pass never ran for the WAITING agent")
	}
	entries := memoryEntries(t, r, "Ada")
	if len(entries) == 0 {
		t.Fatal("session-end pass appended no entry")
	}
	if _, err := os.Stat(filepath.Join(dir, r.SessionID(), "artifacts", "metrics.json")); err != nil {
		t.Fatalf("metrics artifact missing: %v", err)
	}
	// Bo (terminal) got no pass and never saw the note.
	if entries := memoryEntries(t, r, "Bo"); len(entries) != 0 {
		t.Fatalf("terminal agent got a consolidation pass: %+v", entries)
	}
	for _, p := range bo.decisionPrompts() {
		if strings.Contains(p, summary) {
			t.Fatal("Bo's prompt contains Ada's note")
		}
	}
}

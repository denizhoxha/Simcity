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

	// Supersession knobs. numberedSummary answers with a
	// per-call distinct summary so superseded notes are identifiable.
	numberedSummary bool
	// supFirstCurrent supersedes the newest note listed in the current
	// request (a valid supersession once any note exists).
	supFirstCurrent bool
	// supUnknown always supersedes a foreign, unknown note ID.
	supUnknown bool
	// supPrevNote supersedes the oldest note ID seen in a PREVIOUS
	// consolidation request (stale once that note has been superseded).
	supPrevNote bool
	// provPrevWindow cites the first event ID of the previous consolidation
	// request: a real, readable event that is outside the current window.
	provPrevWindow bool
	// provFakeIDOnce cites an unknown event ID in the FIRST consolidation
	// call and a valid ID after: the session-end repair scenario.
	provFakeIDOnce bool
	// firstLongSummary answers the first consolidation with an over-long
	// summary (repair loop), later ones with the normal summary.
	firstLongSummary bool
	// junkAfterN, once set, turns every consolidation call after the
	// N-th into garbage: a valid first pass followed by failing ones.
	junkAfterN int

	curEventIDs  []string // event IDs of the current pass's request
	curNoteIDs   []string // note IDs of the current pass's request
	prevEventIDs []string // event IDs of the previous pass's request
	prevNoteIDs  []string // note IDs of the previous pass's request
	dbg          []string

	// Deterministic ordering gate: gateCh closes when this fake answers
	// its gateAt-th consolidation request (default 1); gateOn, when set,
	// blocks this fake's decisions with dseq >= gateFrom until that
	// channel closes. Tests use it to order consolidations against the
	// other agent's decisions, so windows and prompt renders are
	// deterministic.
	gateCh   chan struct{}
	gateOnce sync.Once
	gateOn   chan struct{}
	gateFrom int // decisions at index >= gateFrom wait on gateOn
	gateAt   int // gateCh closes on this consolidation number (0 = 1)

	// Carryover distillation.
	// distillCalls counts the carryover-distillation requests answered.
	// distillJunk answers garbage, forcing the fallback path.
	// distillSummary overrides the distilled summary (defaults to the
	// note summary) so tests can tell distilled from fallback entries.
	// distillLong answers an over-long summary (validation failure).
	// distillFakeIDOnce cites an unknown event ID in the FIRST
	// distillation call and a valid ID after: the repair scenario.
	distillCalls      int
	distillJunk       bool
	distillLong       bool
	distillSummary    string
	distillFakeIDOnce bool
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
	if strings.Contains(user, agents.CarryoverMarker) {
		f.distillCalls++
		// Note lines look like: - note mem_x (events: evt_a, evt_b): summary
		var events, noteSummaries []string
		for _, line := range strings.Split(user, "\n") {
			i := strings.Index(line, "(events: ")
			if i < 0 {
				continue
			}
			rest := line[i+len("(events: "):]
			j := strings.Index(rest, ")")
			if j <= 0 {
				continue
			}
			events = append(events, strings.Split(rest[:j], ", ")...)
			if k := strings.Index(rest[j:], "): "); k >= 0 {
				noteSummaries = append(noteSummaries, rest[j+k+len("): "):])
			}
		}
		content := ""
		switch {
		case f.distillJunk:
			content = "definitely not json"
		default:
			summary := f.summary
			if summary == "" && len(noteSummaries) > 0 {
				summary = noteSummaries[0]
			}
			if f.distillSummary != "" {
				summary = f.distillSummary
			}
			if f.distillLong {
				summary = strings.Repeat("long ", 150) // 750 chars > the cap
			}
			prov := []string{}
			if len(events) > 0 {
				prov = append(prov, events[0])
			}
			if f.distillFakeIDOnce && f.distillCalls == 1 {
				prov = []string{"evt_does_not_exist_123"}
			}
			b, _ := json.Marshal(struct {
				Summary    string   `json:"summary"`
				Provenance []string `json:"provenance"`
			}{Summary: summary, Provenance: prov})
			content = string(b)
		}
		return &llm.Result{Content: content, Usage: llm.Usage{InputTokens: len(user) / 4, OutputTokens: len(content) / 4}, Latency: time.Millisecond, Model: "fake"}, nil
	}
	if strings.Contains(user, agents.ConsolidationMarker) {
		f.consCalls++
		at := f.gateAt
		if at <= 0 {
			at = 1
		}
		if f.gateCh != nil && f.consCalls >= at {
			f.gateOnce.Do(func() { close(f.gateCh) })
		}
		f.inputChars += len(user)
		var ids []string
		var noteIDs []string
		for _, line := range strings.Split(user, "\n") {
			if i := strings.Index(line, "- id="); i >= 0 {
				rest := line[i+len("- id="):]
				if j := strings.Index(rest, " "); j > 0 {
					ids = append(ids, rest[:j])
				}
			}
			if i := strings.Index(line, "- note "); i >= 0 {
				rest := line[i+len("- note "):]
				if j := strings.Index(rest, ":"); j > 0 {
					noteIDs = append(noteIDs, rest[:j])
				}
			}
		}
		// Per-pass snapshots: the previous PASS's window/notes, so a
		// repair attempt (which re-sends the same window) still cites the
		// genuinely previous window.
		isRepair := strings.Contains(user, "Your previous answer was invalid")
		prevEvents := f.prevEventIDs
		prevNotes := f.prevNoteIDs
		if !isRepair {
			f.prevEventIDs = f.curEventIDs
			f.prevNoteIDs = f.curNoteIDs
			f.curEventIDs = ids
			f.curNoteIDs = noteIDs
		}
		f.dbg = append(f.dbg, fmt.Sprintf("call#%d win=%v notes=%v prevNotes=%v", f.consCalls, ids, noteIDs, prevNotes))
		content := ""
		switch {
		case f.junkAfterN > 0 && f.consCalls > f.junkAfterN:
			content = "definitely not json"
		case f.provFakeIDOnce && f.consCalls == 1:
			content = `{"summary":"x","provenance":["evt_does_not_exist_123"]}`
		case f.provMode == provFakeID:
			content = `{"summary":"x","provenance":["evt_does_not_exist_123"]}`
		case f.provMode == provMemID:
			content = `{"summary":"x","provenance":["mem_some_other_note"]}`
		case f.provMode == provJunk:
			content = "definitely not json"
		default:
			prov := ids
			if f.provPrevWindow && len(prevEvents) > 0 {
				prov = []string{prevEvents[0]}
			}
			summary := f.summary
			if f.numberedSummary {
				summary = fmt.Sprintf("Session note %d for the record.", f.consCalls)
			}
			if f.firstLongSummary && f.consCalls == 1 {
				summary = strings.Repeat("long ", 150) // 750 chars > the 600-char cap
			}
			supersedes := ""
			switch {
			case f.supUnknown:
				supersedes = "mem_does_not_exist_123"
			case f.supFirstCurrent && len(noteIDs) > 0:
				supersedes = noteIDs[0]
			case f.supPrevNote && len(prevNotes) > 0:
				supersedes = prevNotes[len(prevNotes)-1] // the OLDEST note of the previous pass
			}
			resp := struct {
				Summary    string   `json:"summary"`
				Provenance []string `json:"provenance"`
				Supersedes string   `json:"supersedes,omitempty"`
			}{Summary: summary, Provenance: prov, Supersedes: supersedes}
			b, _ := json.Marshal(resp)
			content = string(b)
		}
		return &llm.Result{Content: content, Usage: llm.Usage{InputTokens: len(user) / 4, OutputTokens: len(content) / 4}, Latency: time.Millisecond, Model: "fake"}, nil
	}
	if f.gateOn != nil && f.dseq >= f.gateFrom {
		// Order decisions behind the other agent's consolidation (test
		// gate); never deadlock: honour ctx.
		select {
		case <-f.gateOn:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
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
	return newConsolRunnerIn(t, dir, "", backends, pb, fault)
}

func newConsolRunnerIn(t *testing.T, dir, sessionID string, backends map[string]llm.Backend, pb types.PromptBudgetConfig, fault func(string) error) *agents.Runner {
	t.Helper()
	cfg := agents.RunnerConfig{
		DataDir:                dir,
		SessionID:              sessionID,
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

// longNote is traffic long enough that the section demand exceeds even
// the redistributed budget: the in-cycle consolidation trigger (overflow
// above the threshold) stays deterministic under share redistribution.
func longNote() string {
	return strings.Repeat("The corridor phase is recorded for the record. ", 15)
}

// privNote is private traffic for the same purpose on the private side.
func privNote(n int) string {
	return fmt.Sprintf("Private line %d: ", n) + strings.Repeat("budget pressure. ", 20)
}

// bigNote is the supersession fixture's public traffic: large enough that
// the public section overflows even after unused shares are redistributed
// to it, on every wake once the first messages exist.
func bigNote() string {
	return strings.Repeat("The corridor phase is recorded for the record. ", 25)
}

// The trigger fires only above the configured threshold, at most one
// consolidation call per cycle, entries are appended with real provenance
// readable by the owning agent, and consolidation is reported separately
// from decision calls.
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
	// Resume cursors recorded in the checkpoint.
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
	ada := &consolFake{decisions: []string{sayAction("first " + longNote()), sayAction("second " + bigNote()), waitAction(60000)}, summary: summary}
	bo := &consolFake{decisions: []string{sayAction("ack " + bigNote()), waitAction(60000)}}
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
			t.Fatal("Bo's prompt contains Ada's consolidated note (access violation)")
		}
	}
}

// Below the threshold, IN-CYCLE consolidation never fires. The
// session-end pass is not threshold-gated: it runs once per
// non-FAILED agent and produces exactly one consolidation call each.
func TestConsolidationBelowThresholdSilent(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{decisions: []string{sayAction("hello"), stopAction()}, summary: "s"}
	bo := &consolFake{decisions: []string{stopAction()}, summary: "s"}
	pb := agents.DefaultPromptBudget() // full budget: no overflow
	pb.ConsolidateAbove = 1_000_000
	r := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, pb, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	cons, _ := ada.counts()
	if cons != 1 {
		t.Fatalf("consolidation fired %d times below the threshold; want exactly the one end-pass call", cons)
	}
	if entries := memoryEntries(t, r, "Ada"); len(entries) != 1 {
		t.Fatalf("end pass stored %d entries, want 1: %+v", len(entries), entries)
	}
	snap := r.MetricsSnapshot()
	if snap.EndPassRan != 2 {
		t.Fatalf("end_pass_ran = %d, want 2 (every non-FAILED agent gets the pass)", snap.EndPassRan)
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

	// Resume: a fresh runner over the same data dir. The session ID is
	// passed explicitly: without it, a second boundary between
	// the two runs derives a different time-based session ID and the
	// resume silently creates a new session.
	ada2 := &consolFake{decisions: []string{stopAction()}, summary: summary}
	r2 := newConsolRunnerIn(t, dir, r1.SessionID(), map[string]llm.Backend{"Ada": ada2, "Bo": &consolFake{decisions: []string{waitAction(60000)}}}, pb, nil)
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

// The session-end pass appends one entry per non-FAILED agent even when
// no in-cycle trigger fired (STOPPED agents get the pass too),
// and the session is marked terminal only after it (metrics.json and the
// memory entry both exist with the COMPLETED session). Bo stops (terminal)
// so the session can end while Ada is WAITING.
func TestSessionEndConsolidationPass(t *testing.T) {
	dir := t.TempDir()
	const summary = "Session-end note: the phase is decided."
	pb := agents.DefaultPromptBudget()
	pb.ConsolidateAbove = 1_000_000 // no in-cycle trigger possible
	ada := &consolFake{decisions: []string{sayAction("wrap up"), waitAction(60000)}, summary: summary}
	bo := &consolFake{decisions: []string{stopAction()}, summary: summary + " (bo)"}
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
	// Bo is STOPPED: it still gets the end pass, and the
	// counters show both agents ran.
	if snap := r.MetricsSnapshot(); snap.EndPassRan != 2 {
		t.Fatalf("end_pass_ran = %d, want 2 (STOPPED agents get the pass)", snap.EndPassRan)
	}
	for _, p := range bo.decisionPrompts() {
		if strings.Contains(p, summary) {
			t.Fatal("Bo's prompt contains Ada's note")
		}
	}
}

// Supersession is reachable. The consolidation request shows the
// agent's current notes with their IDs; a later consolidation supersedes
// one, the superseded note is hidden in later prompts, the old entry stays
// in the index file, and the supersession metric increments.
func TestConsolidationSupersessionReachable(t *testing.T) {
	dir := t.TempDir()
	pb := agents.DefaultPromptBudget()
	// The system prompt alone is ~560 tokens: a 700-token total leaves no
	// room for the notes section, so this fixture uses a total where the
	// trigger still overflows AND a consolidated note fits its share.
	pb.TotalTokens = 1400
	pb.ConsolidateAbove = 5
	pb.PrivateShare = 0.3
	pb.PublicShare = 0.1
	pb.NotesShare = 0.5
	pb.CarryoverShare = 0.1
	ada := &consolFake{
		decisions:       []string{sayAction("alpha " + bigNote()), waitAction(60000), waitAction(60000), waitAction(60000), waitAction(60000)},
		numberedSummary: true,
		supFirstCurrent: true,
		gateCh:          make(chan struct{}),
		gateAt:          2, // the gate closes on Ada's SECOND consolidation
	}
	// Deterministic ordering: Bo's messages wake Ada's cycles (overflow
	// is certain under the tiny budget); his stop waits until her second
	// consolidation — which supersedes the first note and renders in her
	// rebuilt decision prompt.
	bo := &consolFake{
		decisions: []string{
			noteAction("Ada", privNote(1)),
			sayAction("ack " + bigNote()),
			noteAction("Ada", privNote(2)),
			sayAction("second " + bigNote()),
			stopAction(),
		},
		gateOn:   ada.gateCh,
		gateFrom: 4,
	}
	r := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, pb, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	entries := memoryEntries(t, r, "Ada")
	if len(entries) < 2 {
		t.Fatalf("entries = %d, want >= 2 (a first note and one superseding it)", len(entries))
	}
	// The second entry supersedes the first (supFirstCurrent picks the
	// newest current note).
	var superseded bool
	for _, e := range entries[1:] {
		if e.Supersedes == entries[0].MemoryID {
			superseded = true
		}
	}
	if !superseded {
		t.Fatalf("no entry supersedes the first note: %+v", entries)
	}
	// The superseded entry is STILL in the index file (append-only).
	data, err := os.ReadFile(filepath.Join(dir, r.SessionID(), "memory", "Ada", "index.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), entries[0].Summary) {
		t.Fatal("the superseded entry was removed from the index file")
	}
	// The supersession metric counted it.
	if snap := r.MetricsSnapshot(); snap.MemorySupersessions == 0 {
		t.Fatal("memory_supersessions not incremented")
	}
	// Later decision prompts render the new note and hide the superseded
	// one (supersede-with-reference in rendering).
	prompts := ada.decisionPrompts()
	if len(prompts) == 0 {
		t.Fatal("no decision prompts recorded")
	}
	last := prompts[len(prompts)-1]
	if strings.Contains(last, entries[0].Summary) {
		t.Fatal("the superseded note still renders in the last prompt")
	}
	sawNew := false
	for _, p := range prompts {
		if strings.Contains(p, entries[1].Summary) {
			sawNew = true
		}
	}
	if !sawNew {
		t.Fatal("the superseding note never rendered in a later prompt")
	}
	// The request that produced the superseding entry listed the current
	// notes (the fix for "supersession is unreachable").
	if ada.consCalls == 0 {
		t.Fatal("no consolidation calls")
	}
}

// A supersedes value naming a foreign/unknown note is rejected: no entry,
// an error record, and the decision path proceeds.
func TestConsolidationSupersedesUnknownRejected(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{decisions: []string{sayAction("proceed"), sayAction("again"), waitAction(60000)}, summary: "s", supUnknown: true}
	bo := &consolFake{decisions: []string{stopAction()}}
	r := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, tinyBudget(5), nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if entries := memoryEntries(t, r, "Ada"); len(entries) != 0 {
		t.Fatalf("entries stored despite an unknown supersedes: %+v", entries)
	}
	errData, err := os.ReadFile(filepath.Join(dir, r.SessionID(), "artifacts", "consolidation_errors.jsonl"))
	if err != nil {
		t.Fatalf("no consolidation error record: %v", err)
	}
	if !strings.Contains(string(errData), "not one of your current notes") {
		t.Fatalf("error record content: %s", errData)
	}
}

// A supersedes value naming a note that has ALREADY been superseded (the
// oldest note ever listed) is rejected, even though the ID is real.
func TestConsolidationSupersedesAlreadySupersededRejected(t *testing.T) {
	dir := t.TempDir()
	// Ada's own say actions keep waking herself, so passes with a
	// non-empty window keep happening; Bo stops early (terminal) so the
	// session can end while Ada is WAITING.
	ada := &consolFake{
		decisions: []string{
			sayAction("open"),
			sayAction("a1"), sayAction("a2"), sayAction("a3"), sayAction("a4"),
			sayAction("a5"), sayAction("a6"), sayAction("a7"), sayAction("a8"),
			sayAction("a9"), sayAction("a10"),
			waitAction(60000), waitAction(60000), waitAction(60000), waitAction(60000),
			waitAction(60000),
		},
		summary:     "s",
		supPrevNote: true,
	}
	bo := &consolFake{decisions: []string{sayAction("b1"), stopAction()}, summary: "s"}
	r := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, tinyBudget(5), nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	entries := memoryEntries(t, r, "Ada")
	if len(entries) < 2 {
		t.Fatalf("entries = %d, want >= 2 (a first note and at least one superseding it)", len(entries))
	}
	// At least one valid supersession happened.
	supersededIDs := map[string]bool{}
	for _, e := range entries {
		if e.Supersedes != "" {
			supersededIDs[e.Supersedes] = true
		}
	}
	if len(supersededIDs) == 0 {
		t.Fatal("no entry supersedes any note")
	}
	// INVARIANT: no entry supersedes a note that ANOTHER entry has
	// superseded — the fake kept naming the oldest note it ever saw, and
	// every attempt to supersede an already-superseded note was rejected.
	for _, e := range entries {
		if e.Supersedes == "" {
			continue
		}
		for _, other := range entries {
			if other.MemoryID != e.MemoryID && other.Supersedes == e.Supersedes {
				t.Fatalf("entry %s supersedes %s which is itself superseded", e.MemoryID, e.Supersedes)
			}
		}
	}
	errData, err := os.ReadFile(filepath.Join(dir, r.SessionID(), "artifacts", "consolidation_errors.jsonl"))
	if err != nil {
		t.Fatalf("no consolidation error record: %v", err)
	}
	if !strings.Contains(string(errData), "not one of your current notes") {
		t.Fatalf("error record content: %s", errData)
	}
}

// Provenance citing a real, readable event OUTSIDE the current window is
// rejected (the v1 rule accepted any readable event, which could make the
// reuse check skip a later window without a summary).
func TestConsolidationProvenanceOutsideWindowRejected(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{
		decisions:      []string{sayAction("one"), sayAction("two"), sayAction("three"), waitAction(60000)},
		provPrevWindow: true,
		summary:        "s",
	}
	bo := &consolFake{decisions: []string{stopAction()}}
	r := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, tinyBudget(5), nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	entries := memoryEntries(t, r, "Ada")
	// At most the first window consolidates; later attempts cite the old
	// window's event and are rejected.
	for _, e := range entries {
		for _, id := range e.Provenance {
			if !strings.HasPrefix(id, "evt_") {
				t.Fatalf("provenance %q is not an event ID", id)
			}
		}
	}
	if len(entries) >= 2 {
		// Possible only if a later window legitimately fit; the rejection
		// record below is the actual assertion.
		_ = entries
	}
	errData, err := os.ReadFile(filepath.Join(dir, r.SessionID(), "artifacts", "consolidation_errors.jsonl"))
	if err != nil {
		t.Fatalf("no consolidation error record: %v", err)
	}
	if !strings.Contains(string(errData), "outside the allowed window") {
		t.Fatalf("error record content: %s", errData)
	}
}

// An over-long summary triggers the repair loop: the first answer is
// rejected, the bounded repair gets one more attempt, and the (valid)
// second answer is stored.
func TestConsolidationOverlongSummaryRepair(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{
		decisions:        []string{sayAction("alpha"), waitAction(60000), waitAction(60000)},
		firstLongSummary: true,
		summary:          "short summary",
	}
	bo := &consolFake{decisions: []string{stopAction()}}
	r := newConsolRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, tinyBudget(5), nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ada.consCalls < 2 {
		t.Fatalf("consolidation calls = %d, want >= 2 (an over-long answer must trigger a repair attempt)", ada.consCalls)
	}
	entries := memoryEntries(t, r, "Ada")
	if len(entries) == 0 {
		t.Fatal("no entry stored after the repair succeeded")
	}
	for _, e := range entries {
		if len([]rune(e.Summary)) > 600 {
			t.Fatalf("stored summary is %d characters, over the cap", len([]rune(e.Summary)))
		}
	}
}

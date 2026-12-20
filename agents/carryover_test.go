package agents_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"corridor/agents"
	"corridor/llm"
	"corridor/types"
)

func carryoverFile(t *testing.T, dir, agent string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "memory", agent, "carryover.jsonl"))
	if err != nil {
		return nil
	}
	return data
}

func newCarryoverRunner(t *testing.T, dir, sessionID string, carryover bool, backends map[string]llm.Backend, pb types.PromptBudgetConfig, fault func(string) error) *agents.Runner {
	t.Helper()
	cfg := agents.RunnerConfig{
		DataDir:                dir,
		SessionID:              sessionID,
		Topic:                  "carryover test",
		Personas:               personas("Ada", "Bo"),
		Backends:               backends,
		PrivateChannel:         true,
		PromptBudget:           pb,
		Carryover:              carryover,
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

// Carryover is OFF by default: no cross-session file is written and the
// prompts carry no carryover section.
func TestCarryoverOffByDefault(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{decisions: []string{sayAction("hello"), stopAction()}, summary: "s"}
	bo := &consolFake{decisions: []string{stopAction()}}
	pb := agents.DefaultPromptBudget()
	pb.ConsolidateAbove = 5
	r := newCarryoverRunner(t, dir, "", false, map[string]llm.Backend{"Ada": ada, "Bo": bo}, pb, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if data := carryoverFile(t, dir, "Ada"); data != nil {
		t.Fatalf("carryover file written with the feature off:\n%s", data)
	}
	for _, p := range ada.decisionPrompts() {
		if strings.Contains(p, "Carryover from previous sessions") {
			t.Fatal("carryover section rendered with the feature off")
		}
	}
}

// Opt-in carryover: session 1 appends a cross-session entry at the
// session-end pass; session 2 (same data dir) renders it ONLY in the
// owning agent's prompt, labelled [inferred], within the 500-token cap;
// and session.json records the flag plus the file version the session
// started from.
func TestCarryoverOptInAcrossSessions(t *testing.T) {
	dir := t.TempDir()
	const summary = "Session one lesson: coordinate before committing."
	pb := agents.DefaultPromptBudget()
	pb.TotalTokens = 700
	pb.ConsolidateAbove = 5
	// Give the carryover share room to render within the tiny budget.
	pb.PrivateShare = 0.2
	pb.PublicShare = 0.2
	pb.NotesShare = 0.3
	pb.CarryoverShare = 0.3

	// --- session 1: Bo stops (terminal) so the session ends while Ada
	// is WAITING; the end pass consolidates Ada and writes her carryover.
	ada1 := &consolFake{decisions: []string{sayAction("first"), sayAction("second"), waitAction(60000)}, summary: summary}
	bo1 := &consolFake{decisions: []string{sayAction("ack"), stopAction()}}
	r1 := newCarryoverRunner(t, dir, "", true, map[string]llm.Backend{"Ada": ada1, "Bo": bo1}, pb, nil)
	if err := runWithTimeout(t, r1, 30*time.Second); err != nil {
		t.Fatalf("session 1: %v", err)
	}
	data := carryoverFile(t, dir, "Ada")
	if data == nil || !strings.Contains(string(data), summary) {
		t.Fatalf("session 1 wrote no carryover entry for Ada:\n%v", data)
	}
	var entry types.CarryoverEntry
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("bad carryover line: %v", err)
			}
		}
	}
	if entry.MemoryID == "" || entry.SessionID != r1.SessionID() {
		t.Fatalf("carryover entry = %+v", entry)
	}

	// --- session 2: fresh session in the same data dir, carryover on.
	ada2 := &consolFake{decisions: []string{stopAction()}, summary: summary}
	bo2 := &consolFake{decisions: []string{stopAction()}}
	r2 := newCarryoverRunner(t, dir, r1.SessionID()+"-two", true, map[string]llm.Backend{"Ada": ada2, "Bo": bo2}, pb, nil)
	if err := runWithTimeout(t, r2, 30*time.Second); err != nil {
		t.Fatalf("session 2: %v", err)
	}

	// Ada's FIRST prompt already carries the note; Bo's never does.
	adaSaw := false
	for _, p := range ada2.decisionPrompts() {
		if strings.Contains(p, "## Carryover from previous sessions (may be wrong)") &&
			strings.Contains(p, "[inferred]") && strings.Contains(p, summary) {
			adaSaw = true
			// Cap check: the carryover section never exceeds 500 tokens.
			sec := p[strings.Index(p, "## Carryover from previous sessions"):]
			if i := strings.Index(sec[1:], "\n\n"); i >= 0 {
				sec = sec[:i+1]
			}
			if tok := agents.EstimateTokens(sec); tok > 500 {
				t.Fatalf("carryover section = %d tokens, cap is 500", tok)
			}
		}
	}
	if !adaSaw {
		t.Fatal("Ada's session-2 prompt never rendered the carryover note")
	}
	for _, p := range bo2.decisionPrompts() {
		if strings.Contains(p, summary) {
			t.Fatal("Bo's prompt contains Ada's carryover (R2.7 violation)")
		}
	}

	// session.json records the flag and the starting version.
	var cfg struct {
		Carryover         bool              `json:"carryover"`
		CarryoverVersions map[string]string `json:"carryover_versions"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, r2.SessionID(), "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Carryover {
		t.Fatal("session.json does not record carryover: true")
	}
	if cfg.CarryoverVersions["Ada"] != entry.MemoryID {
		t.Fatalf("carryover_versions[Ada] = %q, want the starting version %q", cfg.CarryoverVersions["Ada"], entry.MemoryID)
	}
}

// The world layer enforces the access rule: ListCarryover is per-agent
// and an unknown agent is rejected; the metric is reported.
func TestCarryoverWorldAccess(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{decisions: []string{sayAction("x"), waitAction(60000)}, summary: "s"}
	bo := &consolFake{decisions: []string{stopAction()}}
	pb := agents.DefaultPromptBudget()
	pb.ConsolidateAbove = 5
	r := newCarryoverRunner(t, dir, "", true, map[string]llm.Backend{"Ada": ada, "Bo": bo}, pb, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	ctx := context.Background()
	if _, err := r.Hub().ListCarryover(ctx, "Nobody"); err == nil {
		t.Fatal("ListCarryover accepted an unknown agent")
	}
	snap := r.MetricsSnapshot()
	if snap.CarryoverEntriesAppended == 0 {
		t.Fatal("carryover_entries_appended metric not reported")
	}
}

// ---------------------------------------------------------------------------
// Issue #8: the session-end carryover is a DISTILLATION over the agent's
// current notes (one bounded call, valid provenance), with the newest note
// as fallback when the call is refused/fails; the render is newest-first
// and never skips the newest entry.
// ---------------------------------------------------------------------------

func carryoverEntriesOf(t *testing.T, r *agents.Runner, agent string) []types.CarryoverEntry {
	t.Helper()
	entries, err := r.Hub().ListCarryover(context.Background(), agent)
	if err != nil {
		t.Fatalf("ListCarryover: %v", err)
	}
	return entries
}

// A distilled entry: one entry per agent, the distilled summary (not the
// verbatim note), provenance of real cited events, and the metric counts
// the path.
func TestCarryoverDistilledAtSessionEnd(t *testing.T) {
	dir := t.TempDir()
	const noteSummary = "Session one note: coordinate before committing."
	const distilled = "Whole-session lesson: we coordinated before committing and kept the record clean."
	ada := &consolFake{
		decisions:      []string{sayAction("first"), sayAction("second"), waitAction(60000)},
		summary:        noteSummary,
		distillSummary: distilled,
	}
	bo := &consolFake{decisions: []string{sayAction("ack"), stopAction()}}
	pb := agents.DefaultPromptBudget()
	pb.ConsolidateAbove = 5
	r := newCarryoverRunner(t, dir, "", true, map[string]llm.Backend{"Ada": ada, "Bo": bo}, pb, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	entries := carryoverEntriesOf(t, r, "Ada")
	if len(entries) != 1 {
		t.Fatalf("Ada carryover entries = %d, want 1: %+v", len(entries), entries)
	}
	if entries[0].Summary != distilled {
		t.Fatalf("carryover summary = %q, want the distilled %q (not the verbatim note)", entries[0].Summary, distilled)
	}
	if len(entries[0].Provenance) == 0 {
		t.Fatal("distilled carryover has no provenance")
	}
	for _, id := range entries[0].Provenance {
		if !strings.HasPrefix(id, "evt_") {
			t.Fatalf("provenance %q is not an event id", id)
		}
	}
	if cons, _ := ada.counts(); cons < 1 {
		t.Fatal("no consolidation ran")
	}
	ada.mu.Lock()
	distills := ada.distillCalls
	ada.mu.Unlock()
	if distills != 1 {
		t.Fatalf("distillation calls = %d, want exactly 1", distills)
	}
	snap := r.MetricsSnapshot()
	if snap.CarryoverDistilled != 1 || snap.CarryoverFallback != 0 {
		t.Fatalf("carryover paths: distilled=%d fallback=%d, want 1/0", snap.CarryoverDistilled, snap.CarryoverFallback)
	}
	// Bo has no notes (its consolidation never validated): nothing to carry.
	if entries := carryoverEntriesOf(t, r, "Bo"); len(entries) != 0 {
		t.Fatalf("Bo carryover entries = %d, want 0 (no notes, nothing to carry)", len(entries))
	}
}

// An invalid distillation answer falls back to the newest current note;
// the metric counts the fallback path.
func TestCarryoverFallbackOnInvalidDistillation(t *testing.T) {
	dir := t.TempDir()
	const noteSummary = "Session one note: coordinate before committing."
	ada := &consolFake{
		decisions:   []string{sayAction("first"), sayAction("second"), waitAction(60000)},
		summary:     noteSummary,
		distillJunk: true,
	}
	bo := &consolFake{decisions: []string{sayAction("ack"), stopAction()}}
	pb := agents.DefaultPromptBudget()
	pb.ConsolidateAbove = 5
	r := newCarryoverRunner(t, dir, "", true, map[string]llm.Backend{"Ada": ada, "Bo": bo}, pb, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	entries := carryoverEntriesOf(t, r, "Ada")
	if len(entries) != 1 {
		t.Fatalf("Ada carryover entries = %d, want 1 (the fallback must still write)", len(entries))
	}
	if entries[0].Summary != noteSummary {
		t.Fatalf("fallback summary = %q, want the newest note %q", entries[0].Summary, noteSummary)
	}
	snap := r.MetricsSnapshot()
	if snap.CarryoverFallback != 1 || snap.CarryoverDistilled != 0 {
		t.Fatalf("carryover paths: distilled=%d fallback=%d, want 0/1", snap.CarryoverDistilled, snap.CarryoverFallback)
	}
}

// writeCarryoverFile writes carryover entries directly (legacy data from
// before the length cap existed).
func writeCarryoverFile(t *testing.T, dir, agent string, entries []types.CarryoverEntry) {
	t.Helper()
	mdir := filepath.Join(dir, "memory", agent)
	if err := os.MkdirAll(mdir, 0o755); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	for _, e := range entries {
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(mdir, "carryover.jsonl"), []byte(buf.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func legacyCarryover(summary string) types.CarryoverEntry {
	return types.CarryoverEntry{
		MemoryID:   "mem_legacy0001",
		SessionID:  "20260101-000000",
		Kind:       types.CarryoverLesson,
		Origin:     types.OriginInferred,
		Summary:    summary,
		Provenance: []string{"evt_legacy01"},
		CreatedAt:  time.Now().UTC(),
	}
}

// A legacy over-long entry (the Meinl-Reisinger case: 1,939 characters)
// is TRUNCATED to the cap instead of skipped: the newest entry always
// renders.
func TestCarryoverLongEntryTruncatedToCap(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("A long cabinet lesson that runs on and on. ", 60) // ~2,580 chars, well over the 500-token cap
	writeCarryoverFile(t, dir, "Ada", []types.CarryoverEntry{legacyCarryover(long)})

	ada := &consolFake{decisions: []string{sayAction("hello"), waitAction(60000)}, summary: "s"}
	bo := &consolFake{decisions: []string{stopAction()}}
	pb := agents.DefaultPromptBudget()
	pb.ConsolidateAbove = 100 // no in-cycle consolidation noise
	r := newCarryoverRunner(t, dir, "", true, map[string]llm.Backend{"Ada": ada, "Bo": bo}, pb, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	found := false
	for _, p := range ada.decisionPrompts() {
		i := strings.Index(p, "## Carryover from previous sessions")
		if i < 0 {
			continue
		}
		sec := p[i:]
		if j := strings.Index(sec[1:], "\n\n"); j >= 0 {
			sec = sec[:j+1]
		}
		if strings.Contains(sec, "(no carryover fits") {
			t.Fatal("the long entry was skipped instead of truncated")
		}
		if !strings.Contains(sec, "[…]") {
			t.Fatal("the truncated entry carries no ellipsis marker")
		}
		// The cap bounds the ENTRY lines; the section header renders on
		// top of it (~15 tokens).
		if tok := agents.EstimateTokens(sec); tok > 500+20 {
			t.Fatalf("carryover section = %d tokens, cap is 500", tok)
		}
		found = true
	}
	if !found {
		t.Fatal("Ada's prompt never rendered the carryover section")
	}
}

// Render order is newest first and a configured carryover_cap is
// honoured: with a small cap the newest entry renders and the older one
// is left out and counted.
func TestCarryoverNewestFirstWithConfiguredCap(t *testing.T) {
	dir := t.TempDir()
	old := legacyCarryover(strings.Repeat("Old coalition lesson from a much earlier session. ", 8)) // ~450 chars
	writeCarryoverFile(t, dir, "Ada", []types.CarryoverEntry{
		old,
		legacyCarryover("NEW-ENTRY: the current lesson."),
	})

	ada := &consolFake{decisions: []string{sayAction("hello"), waitAction(60000)}, summary: "s"}
	bo := &consolFake{decisions: []string{stopAction()}}
	pb := agents.DefaultPromptBudget()
	pb.ConsolidateAbove = 100
	pb.CarryoverCap = 60 // the configured cap must be honoured (issue #8)
	r := newCarryoverRunner(t, dir, "", true, map[string]llm.Backend{"Ada": ada, "Bo": bo}, pb, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	found := false
	for _, p := range ada.decisionPrompts() {
		i := strings.Index(p, "## Carryover from previous sessions")
		if i < 0 {
			continue
		}
		sec := p[i:]
		if j := strings.Index(sec[1:], "\n\n"); j >= 0 {
			sec = sec[:j+1]
		}
		if !strings.Contains(sec, "NEW-ENTRY") {
			t.Fatal("the NEWEST carryover entry did not render")
		}
		if strings.Contains(sec, "Old coalition lesson") {
			t.Fatal("the older entry rendered under a 60-token cap")
		}
		if !strings.Contains(sec, "outside the current budget share") {
			t.Fatal("the omitted entry is not noted")
		}
		if tok := agents.EstimateTokens(sec); tok > 60+8 {
			t.Fatalf("carryover section = %d tokens, configured cap is 60", tok)
		}
		found = true
	}
	if !found {
		t.Fatal("Ada's prompt never rendered the carryover section")
	}
	if snap := r.MetricsSnapshot(); snap.CarryoverRenderOmitted < 1 {
		t.Fatalf("carryover_render_omitted = %d, want >= 1", snap.CarryoverRenderOmitted)
	}
}

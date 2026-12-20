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

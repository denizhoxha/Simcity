package agents_test

// The session-end pass allows exactly one repair attempt per step, and
// only for the two fault kinds a repair can fix: a provenance citation
// outside the allowed window, and an over-long summary. Budgets stay
// hard; repairs are counted in the metrics.

import (
	"context"
	"testing"
	"time"

	"corridor/agents"
	"corridor/llm"
	"corridor/types"
)

// Out-of-window citation, then a valid repair answer: the note is
// stored and exactly one repair is counted.
func TestEndPassRepairAfterWindowCitation(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{
		decisions:      []string{sayAction("wrap up"), stopAction()},
		summary:        "the phase is decided",
		provFakeIDOnce: true,
	}
	bo := &consolFake{decisions: []string{stopAction()}, summary: "s"}
	r := newEndPassRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ada.consCalls != 2 {
		t.Fatalf("consolidation calls = %d, want 2 (initial + one repair)", ada.consCalls)
	}
	entries := memoryEntries(t, r, "Ada")
	if len(entries) == 0 {
		t.Fatal("the repaired answer was not stored")
	}
	snap := r.MetricsSnapshot()
	if snap.EndPassRepaired != 1 {
		t.Fatalf("end_pass_repaired = %d, want 1", snap.EndPassRepaired)
	}
	if snap.EndPassFailed != 0 {
		t.Fatalf("end_pass_failed = %d, want 0 (the repair succeeded)", snap.EndPassFailed)
	}
	if snap.EndPassRan != 2 {
		t.Fatalf("end_pass_ran = %d, want 2", snap.EndPassRan)
	}
}

// Over-long summary, then a valid repair answer: stored, one repair
// counted, and the repair asked for a shorter version of the same
// summary (not a fresh one).
func TestEndPassRepairAfterLongSummary(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{
		decisions:        []string{sayAction("wrap up"), stopAction()},
		summary:          "short and final",
		firstLongSummary: true,
	}
	bo := &consolFake{decisions: []string{stopAction()}, summary: "s"}
	r := newEndPassRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ada.consCalls != 2 {
		t.Fatalf("consolidation calls = %d, want 2 (initial + one repair)", ada.consCalls)
	}
	entries := memoryEntries(t, r, "Ada")
	if len(entries) == 0 || entries[len(entries)-1].Summary != "short and final" {
		t.Fatalf("entries = %+v, want the repaired (short) summary stored", entries)
	}
	if snap := r.MetricsSnapshot(); snap.EndPassRepaired != 1 || snap.EndPassFailed != 0 {
		t.Fatalf("repaired/failed = %d/%d, want 1/0", snap.EndPassRepaired, snap.EndPassFailed)
	}
}

// Two invalid answers: the step fails after the one repair — exactly
// two backend calls, nothing stored, no repair counted.
func TestEndPassRepairExhaustedFails(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{
		decisions: []string{sayAction("wrap up"), stopAction()},
		provMode:  provFakeID, // every answer cites an unknown event ID
	}
	bo := &consolFake{decisions: []string{stopAction()}, summary: "s"}
	r := newEndPassRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, nil)
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ada.consCalls != 2 {
		t.Fatalf("consolidation calls = %d, want exactly 2 (initial + the one repair)", ada.consCalls)
	}
	if entries := memoryEntries(t, r, "Ada"); len(entries) != 0 {
		t.Fatalf("entries = %+v, want none (the step failed)", entries)
	}
	snap := r.MetricsSnapshot()
	if snap.EndPassFailed != 1 {
		t.Fatalf("end_pass_failed = %d, want 1", snap.EndPassFailed)
	}
	if snap.EndPassRepaired != 0 {
		t.Fatalf("end_pass_repaired = %d, want 0 (the repair did not succeed)", snap.EndPassRepaired)
	}
}

// No budget for the repair (reserve spent and the regular cap full):
// the repair is not made — one call, counted as failed. The cap leaves
// two decision calls: Bo needs at most one (stop), so Ada always gets to
// speak whichever agent runs first, and there is always something for
// her end pass to consolidate.
func TestEndPassRepairRefusedCountsFailed(t *testing.T) {
	dir := t.TempDir()
	one := 1
	ada := &consolFake{
		decisions:      []string{sayAction("wrap up"), waitAction(60000)},
		summary:        "the phase is decided",
		provFakeIDOnce: true,
	}
	bo := &consolFake{decisions: []string{stopAction()}, summary: "s"}
	r := newEndPassRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, func(c *agents.RunnerConfig) {
		c.Budgets = types.Budgets{MaxLLMCalls: 3}
		c.EndPassReserve = &one
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ada.consCalls != 1 {
		t.Fatalf("consolidation calls = %d, want 1 (the repair was refused, not made)", ada.consCalls)
	}
	snap := r.MetricsSnapshot()
	if snap.EndPassFailed != 1 {
		t.Fatalf("end_pass_failed = %d, want 1 (the refused repair fails the step)", snap.EndPassFailed)
	}
	if snap.EndPassRepaired != 0 {
		t.Fatalf("end_pass_repaired = %d, want 0", snap.EndPassRepaired)
	}
	calls, _, _ := r.Hub().BudgetUsage()
	if calls > 3 {
		t.Fatalf("budget calls = %d, over the limit 3", calls)
	}
}

// The carryover distillation gets the same one repair: an out-of-window
// citation is repaired, the entry is distilled (not the fallback), and
// both steps' repairs are counted.
func TestCarryoverDistillRepair(t *testing.T) {
	dir := t.TempDir()
	ada := &consolFake{
		decisions:         []string{sayAction("wrap up"), stopAction()},
		summary:           "the phase is decided",
		provFakeIDOnce:    true,
		distillFakeIDOnce: true,
		distillSummary:    "the carried lesson",
	}
	bo := &consolFake{decisions: []string{stopAction()}, summary: "s"}
	r := newEndPassRunner(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo}, func(c *agents.RunnerConfig) {
		c.Carryover = true
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ada.distillCalls != 2 {
		t.Fatalf("distillation calls = %d, want 2 (initial + one repair)", ada.distillCalls)
	}
	snap := r.MetricsSnapshot()
	if snap.EndPassRepaired != 2 {
		t.Fatalf("end_pass_repaired = %d, want 2 (consolidation + distillation)", snap.EndPassRepaired)
	}
	if snap.CarryoverDistilled != 2 || snap.CarryoverFallback != 0 {
		t.Fatalf("distilled/fallback = %d/%d, want 2/0 (Ada's repaired distillation and Bo's)", snap.CarryoverDistilled, snap.CarryoverFallback)
	}
	entries, err := r.Hub().ListCarryover(context.Background(), "Ada")
	if err != nil || len(entries) != 1 || entries[0].Summary != "the carried lesson" {
		t.Fatalf("carryover entries = %+v (%v), want the distilled lesson", entries, err)
	}
}

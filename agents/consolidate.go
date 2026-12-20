package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"corridor/types"
	"corridor/world"
)

// Bounded consolidation (design v2 M2, spec Q2, owner decision 3):
// summaries cover ONLY the history M1 could not fit, produced inside the
// agent's own cycle (token-budget triggered) plus one pass at session
// end. No background loop, no idle timer, no commit-count trigger.
//
// Rules enforced here:
//   - Inputs are RAW EVENTS ONLY; a summary is never an input to another
//     consolidation (the window is built from event streams, never from
//     the memory index).
//   - Supersede-with-reference; nothing is overwritten (append-only).
//   - At most one consolidation call per cycle, with a maximum input
//     size; the "consolidated up to" cursor lives in the checkpoint
//     (R4.3), so a crash resumes by REUSING stored entries.
//   - A failed or invalid response is bounded by the repair limit, then
//     skipped with an error record; the decision call still proceeds.
//   - Consolidation calls count against the session budget (R5.6) and
//     are reported separately from decision calls.

// ConsolidationPromptVersion identifies the consolidation prompt
// generation (recorded in every entry, R5.3).
const ConsolidationPromptVersion = "corridor-consolidation-v1"

// ConsolidationMarker appears in every consolidation request; scripted
// backends and tests use it to recognise the call. It never appears in a
// decision prompt.
const ConsolidationMarker = "## Consolidation input (raw events)"

// consolidationResponse is the expected JSON shape of a consolidation
// answer: a summary plus the provenance event IDs it was built from.
type consolidationResponse struct {
	Summary    string   `json:"summary"`
	Provenance []string `json:"provenance"`
	Supersedes string   `json:"supersedes,omitempty"`
}

// consolidationStreams lists the streams whose events may enter a
// consolidation window: everything the agent is authorized to read
// (R2.7). Private-sent copies are included: they are the agent's own.
func consolidationStreams(agentID string) []types.StreamID {
	return []types.StreamID{
		types.StreamPublic, types.StreamState, types.StreamInterventions,
		types.PrivateStream(agentID), types.PrivateSentStream(agentID),
	}
}

// consolidateOverflow runs one bounded consolidation pass. It returns
// true when the window was consolidated or reused. Errors are only
// infrastructure errors; a failed/invalid LLM response is bounded here
// and never fails the cycle.
func (a *Agent) consolidateOverflow(ctx context.Context) (bool, error) {
	h := a.hub
	pb := a.promptBudget(nil)
	cp, err := h.LoadCheckpoint(ctx, a.id)
	if err != nil {
		return false, err
	}

	// --- window: unconsolidated RAW events after the memory cursors,
	//     oldest-first, capped at the maximum input size. ---------------
	type streamWindow struct {
		stream types.StreamID
		events []types.Event
		maxSeq int64
	}
	var windows []streamWindow
	inputTokens := 0
	for _, stream := range consolidationStreams(a.id) {
		cursor := int64(-1)
		if v, ok := cp.MemoryCursors[string(stream)]; ok {
			cursor = v
		}
		events, err := h.ListEventsAfter(ctx, a.id, stream, cursor, 0)
		if err != nil {
			return false, err
		}
		var w streamWindow
		w.maxSeq = cursor
		for _, ev := range events {
			line := formatEventLine(ev)
			toks := EstimateTokens(line) + 8 // event-ID framing overhead
			if inputTokens+toks > pb.ConsolidateMaxInput && pb.ConsolidateMaxInput > 0 {
				break // the backlog is chewed oldest-first across passes
			}
			inputTokens += toks
			w.events = append(w.events, ev)
			if ev.StreamSeq > w.maxSeq {
				w.maxSeq = ev.StreamSeq
			}
		}
		if len(w.events) > 0 {
			windows = append(windows, w)
		}
	}
	if len(windows) == 0 {
		return false, nil
	}

	// --- resume: if a stored entry already proves this window was
	//     consolidated, REUSE it (never regenerate: a regenerated summary
	//     would be different text) and just advance the cursors. --------
	windowIDs := map[string]bool{}
	for _, w := range windows {
		for _, ev := range w.events {
			windowIDs[ev.EventID] = true
		}
	}
	entries, err := h.ListMemories(ctx, a.id)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		for _, id := range e.Provenance {
			if windowIDs[id] {
				cursors := map[string]int64{}
				for _, w := range windows {
					cursors[string(w.stream)] = w.maxSeq
				}
				if err := h.AdvanceMemoryCursors(ctx, a.id, cursors); err != nil {
					return false, err
				}
				return true, nil
			}
		}
	}

	// --- authorized event-ID set: provenance must cite real events this
	//     agent may read, and never another memory. -----------------------
	authorized := map[string]bool{}
	for _, stream := range consolidationStreams(a.id) {
		events, err := h.ListEventsAfter(ctx, a.id, stream, 0, 0)
		if err != nil {
			return false, err
		}
		for _, ev := range events {
			authorized[ev.EventID] = true
		}
	}
	memoryIDs := map[string]bool{}
	for _, e := range entries {
		memoryIDs[e.MemoryID] = true
	}

	// --- the consolidation request: raw events only. --------------------
	var input strings.Builder
	input.WriteString(ConsolidationMarker + "\n")
	for _, w := range windows {
		for _, ev := range w.events {
			fmt.Fprintf(&input, "- id=%s %s\n", ev.EventID, formatEventLine(ev))
		}
	}
	sys := "You are consolidating an agent's experience into ONE short memory note.\n" +
		"You are given raw events. Write a concise summary (2-4 sentences) of what they establish, " +
		"in the agent's own voice. Then list, under provenance, the event IDs your summary is based on. " +
		"Cite only event IDs from the input (ids look like evt_...). Never cite another note (mem_...). " +
		"Respond with EXACTLY one JSON object: {\"summary\":\"...\",\"provenance\":[\"evt_...\"],\"supersedes\":\"\"}.\n" +
		"supersedes may name an existing note ID this note replaces, or be empty."
	user := input.String() +
		"\nSummarise these events for the agent. Respond with exactly one JSON object and nothing else."

	model := a.backend.Config().Model
	temperature := a.backend.Config().Temperature
	var lastErrs []string
	maxAttempts := a.cfg.MaxRepairAttempts + 1
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := h.BeginLLMCall(); err != nil {
			var be *world.ErrBudgetExceeded
			if errors.As(err, &be) {
				return false, nil // the decision call's gate handles termination
			}
			return false, err
		}
		msg := user
		if attempt > 1 {
			msg = user + "\n\nYour previous answer was invalid: " + strings.Join(lastErrs, "; ") +
				"\nRespond with exactly one valid JSON object."
		}
		start := time.Now()
		res, cerr := a.backend.Complete(ctx, sys, msg)
		latency := time.Since(start)
		if cerr != nil {
			a.consolidationErrorRecord(ctx, "backend error: "+cerr.Error())
			return false, nil
		}
		entry, verr := parseConsolidation(res.Content, authorized, memoryIDs)
		if verr != nil {
			h.RecordValidationRetry()
			lastErrs = append(lastErrs, verr.Error())
			continue
		}
		entry.MemoryID = types.NewMemoryID()
		entry.Origin = types.OriginInferred
		entry.CreatedAt = time.Now().UTC()
		entry.Consolidation = types.ConsolidationMeta{
			Model: model, Temperature: temperature, PromptVersion: ConsolidationPromptVersion,
		}
		if err := h.AppendMemoryEntry(ctx, a.id, entry); err != nil {
			return false, err
		}
		h.RecordConsolidationUsage(res.Usage.InputTokens, res.Usage.OutputTokens,
			a.backend.Config().EstimatedCost(res.Usage), latency)
		if err := a.runner.fault("after_consolidation_entry"); err != nil {
			return true, err
		}
		cursors := map[string]int64{}
		for _, w := range windows {
			cursors[string(w.stream)] = w.maxSeq
		}
		if err := h.AdvanceMemoryCursors(ctx, a.id, cursors); err != nil {
			return false, err
		}
		return true, nil
	}
	// Bounded repair exhausted: skip with an error record; the decision
	// call still proceeds (R4.4 safe path for consolidation).
	a.consolidationErrorRecord(ctx, "invalid consolidation response: "+strings.Join(lastErrs, "; "))
	return false, nil
}

// parseConsolidation validates the model's answer deterministically:
// non-empty summary; provenance a non-empty list of REAL event IDs the
// agent is authorized to read; never another memory; supersedes (if
// given) an existing note ID.
func parseConsolidation(content string, authorized, memoryIDs map[string]bool) (types.MemoryEntry, error) {
	var entry types.MemoryEntry
	s := strings.TrimSpace(content)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "{"); i >= 0 {
		if j := strings.LastIndex(s, "}"); j > i {
			s = s[i : j+1]
		}
	}
	var resp consolidationResponse
	if err := json.Unmarshal([]byte(s), &resp); err != nil {
		return entry, fmt.Errorf("response is not a JSON object (%v)", err)
	}
	if strings.TrimSpace(resp.Summary) == "" {
		return entry, errors.New("summary is empty")
	}
	if len(resp.Provenance) == 0 {
		return entry, errors.New("provenance is empty")
	}
	for _, id := range resp.Provenance {
		if memoryIDs[id] {
			return entry, fmt.Errorf("provenance %q cites another memory (never allowed)", id)
		}
		if !authorized[id] {
			return entry, fmt.Errorf("provenance %q is not an event readable by this agent", id)
		}
	}
	if resp.Supersedes != "" && !memoryIDs[resp.Supersedes] {
		return entry, fmt.Errorf("supersedes %q is not an existing note", resp.Supersedes)
	}
	entry.Summary = strings.TrimSpace(resp.Summary)
	entry.Provenance = append([]string{}, resp.Provenance...)
	entry.Supersedes = resp.Supersedes
	return entry, nil
}

// consolidationErrorRecord durably keeps a skipped consolidation (R5.6).
func (a *Agent) consolidationErrorRecord(ctx context.Context, cause string) {
	a.hub.RecordProcessError()
	line, _ := json.Marshal(map[string]any{
		"agent":   a.id,
		"cause":   cause,
		"at":      time.Now().UTC(),
		"session": a.hub.SessionID(),
		"skipped": true,
	})
	_ = a.hub.AppendArtifact(ctx, "consolidation_errors.jsonl", append(line, '\n'))
}

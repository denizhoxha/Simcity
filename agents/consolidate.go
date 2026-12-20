package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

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
// generation (recorded in every entry, R5.3). v2 shows the agent's
// current notes so supersession is reachable at all (issue #5): v1 never
// showed note IDs, so supersedes could only ever be a guess.
const ConsolidationPromptVersion = "corridor-consolidation-v2"

// MaxNoteSummaryChars caps the summary length at validation time (issue
// #5): keeps notes short enough for the carryover section and forces the
// repair loop to fix an over-long answer.
const MaxNoteSummaryChars = 600

// ConsolidationOutcome distinguishes the results of one consolidation
// pass so no outcome is silent (issue #3): the caller — the session-end
// pass especially — can tell "nothing to consolidate" from "the budget
// refused" from a real failure.
type ConsolidationOutcome int

const (
	// ConsolidationDone: the window was consolidated or a stored entry
	// was reused for it.
	ConsolidationDone ConsolidationOutcome = iota
	// ConsolidationNothing: no unconsolidated events (nothing to do).
	ConsolidationNothing
	// ConsolidationBudgetBlocked: BeginLLMCall refused (R5.6 hard caps).
	ConsolidationBudgetBlocked
	// ConsolidationFailed: backend error or bounded repair exhausted;
	// an error record was written durably.
	ConsolidationFailed
)

// String names the outcome for logs and metrics.
func (o ConsolidationOutcome) String() string {
	switch o {
	case ConsolidationDone:
		return "ran"
	case ConsolidationNothing:
		return "nothing_to_do"
	case ConsolidationBudgetBlocked:
		return "skipped_budget"
	default:
		return "failed"
	}
}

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

// consolidateOverflow runs one bounded consolidation pass. The outcome
// distinguishes consolidated/reused, nothing-to-do, budget-refused and
// failed; errors are only infrastructure errors. endPass selects the
// session-end gate: the call may use the end-pass reserve and never
// exceeds the full cap (issue #3).
func (a *Agent) consolidateOverflow(ctx context.Context, endPass bool) (ConsolidationOutcome, error) {
	h := a.hub
	pb := a.promptBudget(nil)
	cp, err := h.LoadCheckpoint(ctx, a.id)
	if err != nil {
		return ConsolidationNothing, err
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
			return ConsolidationNothing, err
		}
		var w streamWindow
		w.stream = stream // was never assigned: cursors collapsed under ""
		w.maxSeq = cursor
		for _, ev := range events {
			if ev.EventType == types.EventLifecycle {
				continue // control plane, not conversation: never consolidated, never cited
			}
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
		return ConsolidationNothing, nil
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
		return ConsolidationNothing, err
	}
	for _, e := range entries {
		for _, id := range e.Provenance {
			if windowIDs[id] {
				cursors := map[string]int64{}
				for _, w := range windows {
					cursors[string(w.stream)] = w.maxSeq
				}
				if err := h.AdvanceMemoryCursors(ctx, a.id, cursors); err != nil {
					return ConsolidationNothing, err
				}
				return ConsolidationDone, nil
			}
		}
	}

	// --- authorized provenance set and current notes ---------------------
	// Provenance must cite events from the CURRENT window (plus events
	// cited by a note the answer supersedes); anything else is rejected.
	// The v1 rule ("any readable event") let an entry cite an event
	// outside its window, and the resume-reuse check would then skip a
	// later window without a summary (issue #5).
	currentNotes := map[string][]string{} // note ID -> provenance, current only
	for _, e := range entries {
		if e.Supersedes != "" {
			delete(currentNotes, e.Supersedes)
			continue
		}
		currentNotes[e.MemoryID] = e.Provenance
	}

	// --- the consolidation request: raw events + current notes. ----------
	// The notes section makes supersession reachable: supersedes may name
	// one of the IDs shown here, and only these (issue #5).
	var input strings.Builder
	input.WriteString(ConsolidationMarker + "\n")
	for _, w := range windows {
		for _, ev := range w.events {
			fmt.Fprintf(&input, "- id=%s %s\n", ev.EventID, formatEventLine(ev))
		}
	}
	input.WriteString("\n## Your current notes (you may supersede one of these)\n")
	notesBudget := pb.ConsolidateMaxInput / 4 // fixed sub-budget (issue #5)
	usedNotes := 0
	listed := 0
	if len(currentNotes) == 0 {
		input.WriteString("(none yet)\n")
	} else {
		for i := len(entries) - 1; i >= 0; i-- { // newest first
			e := entries[i]
			if e.Supersedes != "" {
				continue // superseded notes are not listable
			}
			if _, ok := currentNotes[e.MemoryID]; !ok {
				continue
			}
			line := fmt.Sprintf("- note %s: %s", e.MemoryID, e.Summary)
			if notesBudget > 0 && usedNotes+EstimateTokens(line) > notesBudget {
				break // stay inside the sub-budget; entries are newest-first
			}
			usedNotes += EstimateTokens(line)
			input.WriteString(line + "\n")
			listed++
		}
		if listed == 0 {
			input.WriteString("(none within the notes sub-budget)\n")
		}
	}
	sys := "You are consolidating an agent's experience into ONE short memory note.\n" +
		"You are given raw events. Write a concise summary (2-4 sentences, at most " + itoa64(MaxNoteSummaryChars) + " characters) of what they establish, " +
		"in the agent's own voice. Then list, under provenance, the event IDs your summary is based on. " +
		"Cite only event IDs from the input (ids look like evt_...), never an ID outside this window and never another note (mem_...). " +
		"Respond with EXACTLY one JSON object: {\"summary\":\"...\",\"provenance\":[\"evt_...\"],\"supersedes\":\"\"}.\n" +
		"supersedes may name one of the IDs listed under \"Your current notes\" when this note replaces it, " +
		"and is otherwise empty."
	user := input.String() +
		"\nSummarise these events for the agent. Respond with exactly one JSON object and nothing else."

	model := a.backend.Config().Model
	temperature := a.backend.Config().Temperature
	var lastErrs []string
	// The session-end pass makes ONE attempt per step (gap 4): repair
	// retries would eat the small reserve other agents still need; an
	// invalid answer is counted and the fallback path is used instead.
	maxAttempts := a.cfg.MaxRepairAttempts + 1
	if endPass {
		maxAttempts = 1
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		var berr error
		if endPass {
			berr = h.BeginEndPassCall()
		} else {
			berr = h.BeginLLMCall()
		}
		if berr != nil {
			var be *world.ErrBudgetExceeded
			if errors.As(berr, &be) {
				return ConsolidationBudgetBlocked, nil // visible, never silent (issue #3)
			}
			return ConsolidationFailed, berr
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
			return ConsolidationFailed, nil
		}
		entry, verr := parseConsolidation(res.Content, windowIDs, currentNotes, MaxNoteSummaryChars)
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
			return ConsolidationFailed, err
		}
		h.RecordConsolidationUsage(res.Usage.InputTokens, res.Usage.OutputTokens,
			a.backend.Config().EstimatedCost(res.Usage), latency)
		if err := a.runner.fault("after_consolidation_entry"); err != nil {
			return ConsolidationDone, err
		}
		cursors := map[string]int64{}
		for _, w := range windows {
			cursors[string(w.stream)] = w.maxSeq
		}
		if err := h.AdvanceMemoryCursors(ctx, a.id, cursors); err != nil {
			return ConsolidationFailed, err
		}
		return ConsolidationDone, nil
	}
	// Bounded repair exhausted: skip with an error record; the decision
	// call still proceeds (R4.4 safe path for consolidation).
	a.consolidationErrorRecord(ctx, "invalid consolidation response: "+strings.Join(lastErrs, "; "))
	return ConsolidationFailed, nil
}

// parseConsolidation validates the model's answer deterministically:
// non-empty summary within the length cap; provenance a non-empty list of
// event IDs from the CURRENT window (plus events cited by a superseded
// note); never another memory; supersedes (if given) one of the agent's
// own current, non-superseded notes (issue #5).
func parseConsolidation(content string, windowIDs map[string]bool, currentNotes map[string][]string, maxSummaryChars int) (types.MemoryEntry, error) {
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
	if n := utf8.RuneCountInString(strings.TrimSpace(resp.Summary)); n > maxSummaryChars {
		return entry, fmt.Errorf("summary is %d characters, limit is %d", n, maxSummaryChars)
	}
	if len(resp.Provenance) == 0 {
		return entry, errors.New("provenance is empty")
	}
	// supersedes is validated first: it widens the allowed provenance set.
	allowed := map[string]bool{}
	for id := range windowIDs {
		allowed[id] = true
	}
	if resp.Supersedes != "" {
		prov, ok := currentNotes[resp.Supersedes]
		if !ok {
			if strings.HasPrefix(resp.Supersedes, "mem_") {
				return entry, fmt.Errorf("supersedes %q is not one of your current notes (unknown or already superseded)", resp.Supersedes)
			}
			return entry, fmt.Errorf("supersedes %q is not one of your current notes", resp.Supersedes)
		}
		for _, id := range prov {
			allowed[id] = true
		}
	}
	for _, id := range resp.Provenance {
		if strings.HasPrefix(id, "mem_") || currentNotes[id] != nil {
			return entry, fmt.Errorf("provenance %q cites another memory (never allowed)", id)
		}
		if !allowed[id] {
			return entry, fmt.Errorf("provenance %q is not an event in the current window", id)
		}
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

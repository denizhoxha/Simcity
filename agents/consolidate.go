package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"corridor/types"
	"corridor/world"
)

// Bounded consolidation:
// summaries cover ONLY the history retrieval could not fit, produced inside the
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
//    so a crash resumes by REUSING stored entries.
//   - A failed or invalid response is bounded by the repair limit, then
//     skipped with an error record; the decision call still proceeds.
//   - Consolidation calls count against the session budget and
//     are reported separately from decision calls.

// ConsolidationPromptVersion identifies the consolidation prompt
// generation (recorded in every entry). v2 shows the agent's
// current notes so supersession is reachable at all: v1 never
// showed note IDs, so supersedes could only ever be a guess.
const ConsolidationPromptVersion = "corridor-consolidation-v2"

// MaxNoteSummaryChars caps the summary length at validation time (issue
// #5): keeps notes short enough for the carryover section and forces the
// repair loop to fix an over-long answer.
const MaxNoteSummaryChars = 600

// ConsolidationOutcome distinguishes the results of one consolidation
// pass so no outcome is silent: the caller — the session-end
// pass especially — can tell "nothing to consolidate" from "the budget
// refused" from a real failure.
type ConsolidationOutcome int

const (
	// ConsolidationDone: the window was consolidated or a stored entry
	// was reused for it.
	ConsolidationDone ConsolidationOutcome = iota
	// ConsolidationNothing: no unconsolidated events (nothing to do).
	ConsolidationNothing
	// ConsolidationBudgetBlocked: BeginLLMCall refused (hard caps).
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
// consolidation window: everything the agent is authorized to read.
// Private-sent copies are included: they are the agent's own. With a
// rooms declaration the public stream belongs to the lobby alone (an
// agent outside the lobby cannot read it, so it is not listed), and the
// agent's room streams are included — the window (and with it the
// citable provenance) covers exactly what the agent can read.
func (a *Agent) consolidationStreams() []types.StreamID {
	var streams []types.StreamID
	rooms := a.hub.RoomsForAgent(a.id)
	if a.hub.Config().Rooms == nil {
		streams = append(streams, types.StreamPublic)
	} else {
		for _, room := range rooms {
			if room == types.LobbyRoomID {
				streams = append(streams, types.StreamPublic)
				continue
			}
			streams = append(streams, types.RoomStream(room))
		}
	}
	streams = append(streams, types.StreamState, types.StreamInterventions,
		types.PrivateStream(a.id), types.PrivateSentStream(a.id))
	return streams
}

// consolidateOverflow runs one bounded consolidation pass. The outcome
// distinguishes consolidated/reused, nothing-to-do, budget-refused and
// failed; errors are only infrastructure errors. endPass selects the
// session-end gate: the call may use the end-pass reserve and never
// exceeds the full cap.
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
	for _, stream := range a.consolidationStreams() {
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
			if ev.EventType == types.EventLifecycle || types.IsWaitEventType(ev.EventType) {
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
	// later window without a summary.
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
	// one of the IDs shown here, and only these.
	var input strings.Builder
	input.WriteString(ConsolidationMarker + "\n")
	for _, w := range windows {
		for _, ev := range w.events {
			fmt.Fprintf(&input, "- id=%s %s\n", ev.EventID, formatEventLine(ev))
		}
	}
	input.WriteString("\n## Your current notes (you may supersede one of these)\n")
	notesBudget := pb.ConsolidateMaxInput / 4 // fixed sub-budget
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
	var lastFault error
	// In-cycle consolidation repairs with the bounded repair loop. The
	// session-end pass makes ONE attempt plus at most one repair, and
	// only for the two fault kinds a repair can fix: a provenance
	// citation outside the window and an over-long summary. Other
	// invalid answers fail the step at once.
	maxAttempts := a.cfg.MaxRepairAttempts + 1
	if endPass {
		maxAttempts = 2
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		var berr error
		switch {
		case !endPass:
			berr = h.BeginLLMCall()
		case attempt == 2:
			berr = h.BeginEndPassRepairCall()
		default:
			berr = h.BeginEndPassCall()
		}
		if berr != nil {
			var be *world.ErrBudgetExceeded
			if errors.As(berr, &be) {
				if endPass && attempt == 2 {
					// A refused repair: the step counts as failed.
					a.consolidationErrorRecord(ctx, "repair call refused: "+be.Reason)
					return ConsolidationFailed, nil
				}
				return ConsolidationBudgetBlocked, nil // visible, never silent
			}
			return ConsolidationFailed, berr
		}
		msg := user
		if attempt > 1 {
			if endPass {
				msg = user + repairMessage(lastFault, windowIDs)
			} else {
				msg = user + "\n\nYour previous answer was invalid: " + strings.Join(lastErrs, "; ") +
					"\nRespond with exactly one valid JSON object."
			}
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
			lastFault = verr
			if endPass && attempt == 1 && !repairableFault(verr) {
				break // the one repair is only for the two fixable kinds
			}
			continue
		}
		if endPass && attempt == 2 {
			h.RecordEndPassRepaired()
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
	// call still proceeds (safe path for consolidation).
	a.consolidationErrorRecord(ctx, "invalid consolidation response: "+strings.Join(lastErrs, "; "))
	return ConsolidationFailed, nil
}

// summaryTooLongError: the answer's summary exceeds the character cap.
// It carries the summary that was sent so a repair can ask for a
// shorter version of the same text instead of a fresh one.
type summaryTooLongError struct {
	Length  int
	Limit   int
	Summary string
}

func (e *summaryTooLongError) Error() string {
	return fmt.Sprintf("summary is %d characters, limit is %d", e.Length, e.Limit)
}

// provenanceWindowError: the answer cites event IDs outside the allowed
// set. It carries the offending IDs so a repair can name them and list
// what may be cited instead.
type provenanceWindowError struct {
	IDs []string
}

func (e *provenanceWindowError) Error() string {
	return fmt.Sprintf("provenance cites event IDs outside the allowed window: %s", strings.Join(e.IDs, ", "))
}

// repairableFault reports whether the session-end pass may spend its
// one repair attempt on this answer fault.
func repairableFault(err error) bool {
	switch err.(type) {
	case *summaryTooLongError, *provenanceWindowError:
		return true
	}
	return false
}

// repairMessage renders the repair instruction for one fault kind, naming
// the problem concretely: the allowed event IDs, or the character limit
// and the length that was sent (with the summary to shorten).
func repairMessage(fault error, allowed map[string]bool) string {
	switch f := fault.(type) {
	case *summaryTooLongError:
		return fmt.Sprintf("\n\nYour summary is %d characters; the limit is %d. "+
			"Respond with exactly one JSON object: a version of this same summary shortened to at most %d characters, keeping its meaning and the same provenance.\nYour summary: %s", f.Length, f.Limit, f.Limit, f.Summary)
	case *provenanceWindowError:
		ids := make([]string, 0, len(allowed))
		for id := range allowed {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		return fmt.Sprintf("\n\nYour answer cited event IDs that are not allowed: %s. "+
			"Cite only these event IDs: %s.\nRespond with exactly one JSON object and nothing else.", strings.Join(f.IDs, ", "), strings.Join(ids, ", "))
	}
	return ""
}

// parseConsolidation validates the model's answer deterministically:
// non-empty summary within the length cap; provenance a non-empty list of
// event IDs from the CURRENT window (plus events cited by a superseded
// note); never another memory; supersedes (if given) one of the agent's
// own current, non-superseded notes. The two faults a session-end
// repair can fix are returned as *summaryTooLongError (with the summary
// that was sent) and *provenanceWindowError (with the offending IDs).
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
		// The answer is kept with the error: the repair asks for a
		// shorter version of this same summary.
		entry.Summary = strings.TrimSpace(resp.Summary)
		return entry, &summaryTooLongError{Length: n, Limit: maxSummaryChars, Summary: entry.Summary}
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
	var outside []string
	for _, id := range resp.Provenance {
		if strings.HasPrefix(id, "mem_") || currentNotes[id] != nil {
			return entry, fmt.Errorf("provenance %q cites another memory (never allowed)", id)
		}
		if !allowed[id] {
			outside = append(outside, id)
		}
	}
	if len(outside) > 0 {
		return entry, &provenanceWindowError{IDs: outside}
	}
	entry.Summary = strings.TrimSpace(resp.Summary)
	entry.Provenance = append([]string{}, resp.Provenance...)
	entry.Supersedes = resp.Supersedes
	return entry, nil
}

// consolidationErrorRecord durably keeps a skipped consolidation.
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

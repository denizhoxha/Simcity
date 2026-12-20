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

// Session-end carryover: one entry per agent that covers the
// WHOLE session. The entry is distilled with ONE bounded model call over
// the agent's current notes (their IDs, summaries and cited events);
// when that call is refused, fails or times out, the fallback is the
// newest current note — cut to the length cap only if it was written
// before the cap existed. Which path was taken is counted in the metrics.

// CarryoverMarker appears in every carryover-distillation request; the
// scripted backends and tests use it to recognise the call.
const CarryoverMarker = "## Carryover distillation input (notes)"

// carryoverResponse is the expected JSON shape of a distillation answer.
type carryoverResponse struct {
	Summary    string   `json:"summary"`
	Provenance []string `json:"provenance"`
}

// carryoverOutcome names the distillation outcome for logs and metrics.
type carryoverOutcome int

const (
	carryoverNone       carryoverOutcome = iota // no current notes: nothing to carry
	carryoverDistilled                          // the model call produced the entry
	carryoverRefused                            // the budget refused the call
	carryoverCallFailed                         // backend error or invalid answer
)

func (o carryoverOutcome) String() string {
	switch o {
	case carryoverDistilled:
		return "distilled"
	case carryoverRefused:
		return "refused"
	case carryoverCallFailed:
		return "call failed"
	default:
		return "nothing to carry"
	}
}

// currentNotes returns the agent's non-superseded memory entries, newest
// first, plus the superseded set.
func (a *Agent) currentNotes(ctx context.Context) ([]types.MemoryEntry, map[string]bool, error) {
	entries, err := a.hub.ListMemories(ctx, a.id)
	if err != nil {
		return nil, nil, err
	}
	superseded := map[string]bool{}
	for _, e := range entries {
		if e.Supersedes != "" {
			superseded[e.Supersedes] = true
		}
	}
	var current []types.MemoryEntry
	for i := len(entries) - 1; i >= 0; i-- { // newest first
		if !superseded[entries[i].MemoryID] {
			current = append(current, entries[i])
		}
	}
	return current, superseded, nil
}

// distillCarryover runs the distillation call over the agent's current
// notes, with one repair attempt for the two faults a repair can fix
// (a provenance citation outside the allowed set, an over-long summary).
// The input is bounded by ConsolidateMaxInput tokens;
// validation: non-empty summary within MaxNoteSummaryChars, provenance a
// non-empty list of event IDs cited by the notes it used (never a note
// ID). The call uses the end-pass reserve (BeginEndPassCall) and the
// repair the repair budget (BeginEndPassRepairCall); both are refused —
// never fatal — when a budget says no.
func (a *Agent) distillCarryover(ctx context.Context) (types.CarryoverEntry, carryoverOutcome, error) {
	h := a.hub
	current, _, err := a.currentNotes(ctx)
	if err != nil {
		return types.CarryoverEntry{}, carryoverCallFailed, err
	}
	if len(current) == 0 {
		return types.CarryoverEntry{}, carryoverNone, nil
	}
	pb := a.promptBudget(nil)

	var input strings.Builder
	input.WriteString(CarryoverMarker + "\n")
	used := 0
	listed := 0
	allowed := map[string]bool{}
	for _, e := range current { // newest first, bounded input
		line := fmt.Sprintf("- note %s (events: %s): %s", e.MemoryID, strings.Join(e.Provenance, ", "), e.Summary)
		toks := EstimateTokens(line)
		if pb.ConsolidateMaxInput > 0 && used+toks > pb.ConsolidateMaxInput {
			break
		}
		used += toks
		for _, id := range e.Provenance {
			allowed[id] = true
		}
		input.WriteString(line + "\n")
		listed++
	}
	if listed == 0 {
		return types.CarryoverEntry{}, carryoverCallFailed, nil // notes exist but none fit: fall back
	}
	sys := "You are distilling an agent's own memory notes into ONE carryover lesson for the agent's next session.\n" +
		"You are given the agent's current notes with the events each cites. Write ONE concise lesson (2-4 sentences, at most " +
		itoa64(MaxNoteSummaryChars) + " characters) covering what the whole session established, in the agent's own voice.\n" +
		"Then list, under provenance, the event IDs your lesson is based on. Cite only event IDs shown in the input " +
		"(ids look like evt_...), never a note ID (mem_...).\n" +
		"Respond with EXACTLY one JSON object: {\"summary\":\"...\",\"provenance\":[\"evt_...\"]}."
	user := input.String() + "\nDistil these notes into one carryover lesson. Respond with exactly one JSON object and nothing else."

	var lastFault error
	for attempt := 1; attempt <= 2; attempt++ {
		var berr error
		if attempt == 1 {
			berr = h.BeginEndPassCall()
		} else {
			berr = h.BeginEndPassRepairCall()
		}
		if berr != nil {
			var be *world.ErrBudgetExceeded
			if errors.As(berr, &be) {
				if attempt == 1 {
					return types.CarryoverEntry{}, carryoverRefused, nil
				}
				// A refused repair: the step counts as failed and the
				// caller falls back to the newest note.
				return types.CarryoverEntry{}, carryoverCallFailed, nil
			}
			return types.CarryoverEntry{}, carryoverCallFailed, berr
		}
		msg := user
		if attempt == 2 {
			msg = user + repairMessage(lastFault, allowed)
		}
		res, cerr := a.backend.Complete(ctx, sys, msg)
		if cerr != nil {
			return types.CarryoverEntry{}, carryoverCallFailed, nil
		}
		entry, verr := parseCarryoverDistillation(res.Content, allowed, MaxNoteSummaryChars)
		if verr != nil {
			h.RecordValidationRetry()
			if attempt == 1 && repairableFault(verr) {
				lastFault = verr
				continue // the one repair attempt
			}
			return types.CarryoverEntry{}, carryoverCallFailed, nil
		}
		if attempt == 2 {
			h.RecordEndPassRepaired()
		}
		entry.MemoryID = types.NewMemoryID()
		entry.SessionID = h.SessionID()
		entry.Kind = types.CarryoverLesson
		entry.Origin = types.OriginInferred
		entry.CreatedAt = time.Now().UTC()
		return entry, carryoverDistilled, nil
	}
	return types.CarryoverEntry{}, carryoverCallFailed, nil
}

// parseCarryoverDistillation validates the distillation answer
// deterministically: non-empty summary within the cap; provenance a
// non-empty list of events cited by the notes the call was given; never
// a note ID. The two repairable faults are *summaryTooLongError (with
// the summary that was sent) and *provenanceWindowError (with the
// offending IDs).
func parseCarryoverDistillation(content string, allowed map[string]bool, maxSummaryChars int) (types.CarryoverEntry, error) {
	var out types.CarryoverEntry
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
	var resp carryoverResponse
	if err := json.Unmarshal([]byte(s), &resp); err != nil {
		return out, fmt.Errorf("response is not a JSON object (%v)", err)
	}
	if strings.TrimSpace(resp.Summary) == "" {
		return out, errors.New("summary is empty")
	}
	if n := utf8.RuneCountInString(strings.TrimSpace(resp.Summary)); n > maxSummaryChars {
		out.Summary = strings.TrimSpace(resp.Summary)
		return out, &summaryTooLongError{Length: n, Limit: maxSummaryChars, Summary: out.Summary}
	}
	if len(resp.Provenance) == 0 {
		return out, errors.New("provenance is empty")
	}
	var outside []string
	for _, id := range resp.Provenance {
		if strings.HasPrefix(id, "mem_") {
			return out, fmt.Errorf("provenance %q cites another memory (never allowed)", id)
		}
		if !allowed[id] {
			outside = append(outside, id)
		}
	}
	if len(outside) > 0 {
		return out, &provenanceWindowError{IDs: outside}
	}
	out.Summary = strings.TrimSpace(resp.Summary)
	out.Provenance = append([]string{}, resp.Provenance...)
	return out, nil
}

package world

import (
	"fmt"
	"time"
)

// Budget enforcement (R5.6, R6.2): session execution budgets are enforced,
// not advisory. Exhausting a budget triggers the safety cap.

// ErrBudgetExceeded reports which budget was exhausted.
type ErrBudgetExceeded struct {
	Reason string
}

func (e *ErrBudgetExceeded) Error() string {
	return fmt.Sprintf("world: session budget exceeded: %s", e.Reason)
}

// BudgetStatus is the current budget position (R5.6).
type BudgetStatus struct {
	Exceeded bool
	Reason   string
	LLMCalls int
	Tokens   int
	CostUSD  float64
	Elapsed  time.Duration
}

func (h *Hub) budgetExceededLocked() (string, bool) {
	return h.budgetReasonLocked(false)
}

// budgetReasonLocked checks the session budgets. allowReserve is set by
// the session-end consolidation pass: the LLM-call cap then applies at
// its FULL value (the reserve is the pass's), while token, cost and
// wall-clock caps are hard for everyone (issue #3, R5.6 extension).
func (h *Hub) budgetReasonLocked(allowReserve bool) (string, bool) {
	b := h.cfg.Budgets
	if b.MaxLLMCalls > 0 {
		limit := b.MaxLLMCalls
		if h.endPassReserve > 0 && !allowReserve {
			limit -= h.endPassReserve
			if limit < 0 {
				limit = 0
			}
		}
		if h.budgetCalls >= limit {
			if limit < b.MaxLLMCalls {
				return fmt.Sprintf("max LLM calls (%d) reached, %d reserved for the session-end pass", b.MaxLLMCalls, b.MaxLLMCalls-limit), true
			}
			return fmt.Sprintf("max LLM calls (%d) reached", b.MaxLLMCalls), true
		}
	}
	if b.MaxTokens > 0 && h.budgetTokens >= b.MaxTokens {
		return fmt.Sprintf("max tokens (%d) reached", b.MaxTokens), true
	}
	if b.MaxCostUSD > 0 && h.budgetCost >= b.MaxCostUSD {
		return fmt.Sprintf("max cost ($%.4f) reached", b.MaxCostUSD), true
	}
	if b.MaxWallClockSec > 0 {
		elapsed := time.Since(h.cfg.CreatedAt)
		if elapsed >= time.Duration(b.MaxWallClockSec*float64(time.Second)) {
			return fmt.Sprintf("max wall clock (%.0fs) reached", b.MaxWallClockSec), true
		}
	}
	return "", false
}

// SetEndPassReserve reserves part of the session LLM-call cap for the
// session-end consolidation pass (issue #3, extension of R5.6): decision
// and in-cycle consolidation calls stop one call per reserved slot
// early, and only the end pass (BeginEndPassCall) may use the reserve.
// n <= 0 turns the reserve off. The total call count never exceeds
// MaxLLMCalls. Token, cost and wall-clock caps get no reserve.
func (h *Hub) SetEndPassReserve(n int) {
	h.mu.Lock()
	if n < 0 {
		n = 0
	}
	h.endPassReserve = n
	h.mu.Unlock()
}

// BudgetStatus returns the current budget position.
func (h *Hub) BudgetStatus() BudgetStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	reason, exceeded := h.budgetExceededLocked()
	elapsed := time.Since(h.cfg.CreatedAt)
	return BudgetStatus{
		Exceeded: exceeded,
		Reason:   reason,
		LLMCalls: h.budgetCalls,
		Tokens:   h.budgetTokens,
		CostUSD:  h.budgetCost,
		Elapsed:  elapsed,
	}
}

// BeginLLMCall atomically accounts for one upcoming LLM call and refuses
// it when a budget is already exhausted (R5.6 enforced, R6.2 safety cap).
// It respects the session-end pass reserve (SetEndPassReserve): decision
// and in-cycle consolidation calls stop early when a reserve is set.
func (h *Hub) BeginLLMCall() error {
	return h.beginLLMCall(false)
}

// BeginEndPassCall is BeginLLMCall for the session-end consolidation
// pass: it may use the reserve, and it never exceeds the full cap.
func (h *Hub) BeginEndPassCall() error {
	return h.beginLLMCall(true)
}

func (h *Hub) beginLLMCall(allowReserve bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if reason, exceeded := h.budgetReasonLocked(allowReserve); exceeded {
		return &ErrBudgetExceeded{Reason: reason}
	}
	h.budgetCalls++
	return nil
}

// RecordLLMUsage accounts for tokens, estimated cost and decision latency
// (R5.6) after an LLM call.
func (h *Hub) RecordLLMUsage(tokensIn, tokensOut int, costUSD float64, latency time.Duration) {
	h.mu.Lock()
	h.budgetTokens += tokensIn + tokensOut
	h.budgetCost += costUSD
	h.mu.Unlock()
	h.metrics.recordLLM(tokensIn, tokensOut, costUSD)
	h.metrics.recordDecisionLatency(latency)
}

// BudgetUsage returns cumulative usage counters (R5.6).
func (h *Hub) BudgetUsage() (calls, tokens int, cost float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.budgetCalls, h.budgetTokens, h.budgetCost
}

// RecordConsolidationUsage accounts one bounded-consolidation LLM call
// (design v2 M2): tokens and cost count against the session budget
// (R5.6) and are reported separately from decision calls.
func (h *Hub) RecordConsolidationUsage(tokensIn, tokensOut int, costUSD float64, latency time.Duration) {
	h.mu.Lock()
	h.budgetTokens += tokensIn + tokensOut
	h.budgetCost += costUSD
	h.mu.Unlock()
	h.metrics.recordConsolidation(tokensIn, tokensOut, costUSD, latency)
}

// RecordRetrieval counts retrieval candidates and selections (design v2
// section 6; additive metrics).
func (h *Hub) RecordRetrieval(candidates, selected int) {
	h.metrics.recordRetrieval(candidates, selected)
}

// RecordPrivateTextLeak counts one public message reproducing text from
// a private event the speaker received (descriptive only, design v2
// section 6).
func (h *Hub) RecordPrivateTextLeak() { h.metrics.recordPrivateTextLeak() }

// RecordCarryoverAppended counts carryover entries appended at session
// end (design v2 M4).
func (h *Hub) RecordCarryoverAppended(n int) { h.metrics.recordCarryoverAppended(n) }

// RecordEndPassOutcome counts one session-end-pass outcome per agent
// (issue #3): every outcome is visible in the metrics.
func (h *Hub) RecordEndPassOutcome(outcome string) { h.metrics.recordEndPass(outcome) }

// RecordCarryoverPath counts which path produced a session-end carryover
// entry (issue #8): true = distilled with a model call, false = fallback
// copy of the newest current note.
func (h *Hub) RecordCarryoverPath(distilled bool) { h.metrics.recordCarryoverPath(distilled) }

// RecordCarryoverOmitted counts carryover entries a prompt render left
// out of the section (issue #8).
func (h *Hub) RecordCarryoverOmitted(n int) { h.metrics.recordCarryoverOmitted(n) }

// RecordClosingTurnRun counts one goal closing-turn decision cycle that
// ran (amendment A-09).
func (h *Hub) RecordClosingTurnRun() { h.metrics.recordClosingTurnRun() }

// RecordClosingTurnSkipped counts one closing turn a budget refused
// (amendment A-09).
func (h *Hub) RecordClosingTurnSkipped() { h.metrics.recordClosingTurnSkipped() }

package world

import (
	"fmt"
	"time"
)

// Budget enforcement: session execution budgets are enforced,
// not advisory. Exhausting a budget triggers the safety cap.

// ErrBudgetExceeded reports which budget was exhausted.
type ErrBudgetExceeded struct {
	Reason string
}

func (e *ErrBudgetExceeded) Error() string {
	return fmt.Sprintf("world: session budget exceeded: %s", e.Reason)
}

// BudgetStatus is the current budget position.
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
// wall-clock caps are hard for everyone.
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
// session-end consolidation pass: decision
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
// it when a budget is already exhausted (enforced, safety cap).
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

// BeginEndPassRepairCall accounts one end-pass repair attempt: it uses
// the end-pass reserve when a slot is left, otherwise the regular call
// budget when it has room, and is refused when neither does. Budgets
// stay hard: a refused repair means the step counts as failed.
func (h *Hub) BeginEndPassRepairCall() error {
	if err := h.beginLLMCall(true); err == nil {
		return nil
	}
	return h.beginLLMCall(false)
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
// after an LLM call.
func (h *Hub) RecordLLMUsage(tokensIn, tokensOut int, costUSD float64, latency time.Duration) {
	h.mu.Lock()
	h.budgetTokens += tokensIn + tokensOut
	h.budgetCost += costUSD
	h.mu.Unlock()
	h.metrics.recordLLM(tokensIn, tokensOut, costUSD)
	h.metrics.recordDecisionLatency(latency)
}

// BudgetUsage returns cumulative usage counters.
func (h *Hub) BudgetUsage() (calls, tokens int, cost float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.budgetCalls, h.budgetTokens, h.budgetCost
}

// RecordConsolidationUsage accounts one bounded-consolidation LLM call:
// tokens and cost count against the session budget
// and are reported separately from decision calls.
func (h *Hub) RecordConsolidationUsage(tokensIn, tokensOut int, costUSD float64, latency time.Duration) {
	h.mu.Lock()
	h.budgetTokens += tokensIn + tokensOut
	h.budgetCost += costUSD
	h.mu.Unlock()
	h.metrics.recordConsolidation(tokensIn, tokensOut, costUSD, latency)
}

// RecordRetrieval counts retrieval candidates and selections (additive
// metrics).
func (h *Hub) RecordRetrieval(candidates, selected int) {
	h.metrics.recordRetrieval(candidates, selected)
}

// RecordPrivateTextLeak counts one public message reproducing text from
// a private event the speaker received (descriptive only).
func (h *Hub) RecordPrivateTextLeak() { h.metrics.recordPrivateTextLeak() }

// RecordCarryoverAppended counts carryover entries appended at session
// end.
func (h *Hub) RecordCarryoverAppended(n int) { h.metrics.recordCarryoverAppended(n) }

// RecordEndPassOutcome counts one session-end-pass outcome per agent:
// every outcome is visible in the metrics.
func (h *Hub) RecordEndPassOutcome(outcome string) { h.metrics.recordEndPass(outcome) }

// RecordEndPassRepaired counts one session-end-pass step whose invalid
// answer was repaired by the one repair attempt.
func (h *Hub) RecordEndPassRepaired() { h.metrics.recordEndPassRepaired() }

// RecordCarryoverPath counts which path produced a session-end carryover
// entry: true = distilled with a model call, false = fallback
// copy of the newest current note.
func (h *Hub) RecordCarryoverPath(distilled bool) { h.metrics.recordCarryoverPath(distilled) }

// RecordCarryoverOmitted counts carryover entries a prompt render left
// out of the section.
func (h *Hub) RecordCarryoverOmitted(n int) { h.metrics.recordCarryoverOmitted(n) }

// RecordClosingTurnRun counts one goal closing-turn decision cycle that
// ran.
func (h *Hub) RecordClosingTurnRun() { h.metrics.recordClosingTurnRun() }

// RecordClosingTurnSkipped counts one closing turn a budget refused.
func (h *Hub) RecordClosingTurnSkipped() { h.metrics.recordClosingTurnSkipped() }

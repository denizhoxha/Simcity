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
	b := h.cfg.Budgets
	if b.MaxLLMCalls > 0 && h.budgetCalls >= b.MaxLLMCalls {
		return fmt.Sprintf("max LLM calls (%d) reached", b.MaxLLMCalls), true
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
func (h *Hub) BeginLLMCall() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if reason, exceeded := h.budgetExceededLocked(); exceeded {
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

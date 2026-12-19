package world

import (
	"sort"
	"sync"
	"time"

	"corridor/types"
)

// Metrics collects cost and latency quantities per session (R5.6): LLM
// calls and tokens, event-to-wake-up latency (push path), decision
// latency, action-persistence latency, validation retries, errors and
// recovery attempts. Percentiles (P50/P95) are reported alongside
// averages.
type Metrics struct {
	mu sync.Mutex

	commits           int
	wakeLatMs         []float64
	decisionLatMs     []float64
	applyLatMs        []float64
	llmCalls          int
	tokensIn          int
	tokensOut         int
	costUSD           float64
	validationRetries int
	processErrors     int
	recoveryAttempts  int
	applyDuplicates   int
	actionsByType     map[string]int // action name -> applied count (M5: additive visibility)
	notesByRecipient  map[string]int // recipient name -> private note+whisper count (M5)
}

// MetricsSnapshot is a point-in-time metrics report (R5.6).
type MetricsSnapshot struct {
	Commits              int     `json:"commits"`
	LLMCalls             int     `json:"llm_calls"`
	TokensIn             int     `json:"tokens_in"`
	TokensOut            int     `json:"tokens_out"`
	CostUSD              float64 `json:"cost_usd"`
	ValidationRetries    int     `json:"validation_retries"`
	ProcessErrors        int     `json:"process_errors"`
	RecoveryAttempts     int     `json:"recovery_attempts"`
	ApplyDuplicates      int     `json:"apply_duplicates"`
	WakeLatencyP50Ms     float64 `json:"wake_latency_p50_ms"`
	WakeLatencyP95Ms     float64 `json:"wake_latency_p95_ms"`
	WakeLatencyAvgMs     float64 `json:"wake_latency_avg_ms"`
	DecisionLatencyP50Ms float64 `json:"decision_latency_p50_ms"`
	DecisionLatencyP95Ms float64 `json:"decision_latency_p95_ms"`
	DecisionLatencyAvgMs float64 `json:"decision_latency_avg_ms"`
	ApplyLatencyP50Ms    float64 `json:"apply_latency_p50_ms"`
	ApplyLatencyP95Ms    float64 `json:"apply_latency_p95_ms"`
	ApplyLatencyAvgMs    float64 `json:"apply_latency_avg_ms"`
	// ActionsByType counts applied decisions per action kind (say/note/
	// whisper/change_state/wait/stop). Additive to the R5.6 schema (M5).
	ActionsByType map[string]int `json:"actions_by_type"`
	// NotesSentByRecipient counts private note+whisper messages per
	// recipient. Additive to the R5.6 schema (M5).
	NotesSentByRecipient map[string]int `json:"notes_sent_by_recipient"`
}

func (m *Metrics) recordCommit() {
	m.mu.Lock()
	m.commits++
	m.mu.Unlock()
}

// recordWakeLatency records event-to-wake latency (R5.6, measured
// separately from LLM decision latency). Nanosecond resolution: in-process
// wakes are sub-microsecond.
func (m *Metrics) recordWakeLatency(d time.Duration) {
	m.mu.Lock()
	m.wakeLatMs = append(m.wakeLatMs, float64(d.Nanoseconds())/1e6)
	m.mu.Unlock()
}

// recordDecisionLatency records LLM inference latency (R5.6).
func (m *Metrics) recordDecisionLatency(d time.Duration) {
	m.mu.Lock()
	m.decisionLatMs = append(m.decisionLatMs, float64(d.Nanoseconds())/1e6)
	m.mu.Unlock()
}

func (m *Metrics) recordApplyLatency(d time.Duration) {
	m.mu.Lock()
	m.applyLatMs = append(m.applyLatMs, float64(d.Nanoseconds())/1e6)
	m.mu.Unlock()
}

func (m *Metrics) recordLLM(in, out int, cost float64) {
	m.mu.Lock()
	m.llmCalls++
	m.tokensIn += in
	m.tokensOut += out
	m.costUSD += cost
	m.mu.Unlock()
}

func (m *Metrics) recordValidationRetry() {
	m.mu.Lock()
	m.validationRetries++
	m.mu.Unlock()
}

func (m *Metrics) recordError() {
	m.mu.Lock()
	m.processErrors++
	m.mu.Unlock()
}

func (m *Metrics) recordRecovery() {
	m.mu.Lock()
	m.recoveryAttempts++
	m.mu.Unlock()
}

func (m *Metrics) recordApplyDuplicate() {
	m.mu.Lock()
	m.applyDuplicates++
	m.mu.Unlock()
}

// recordAction counts one successfully applied action (M5: private-channel
// visibility in metrics without manual decision counting). recipient is
// only set for the private actions (note/whisper); it is empty otherwise.
func (m *Metrics) recordAction(action types.ActionType, recipient string) {
	m.mu.Lock()
	if m.actionsByType == nil {
		m.actionsByType = map[string]int{}
	}
	m.actionsByType[string(action)]++
	if recipient != "" {
		if m.notesByRecipient == nil {
			m.notesByRecipient = map[string]int{}
		}
		m.notesByRecipient[recipient]++
	}
	m.mu.Unlock()
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	rank := p / 100.0 * float64(len(sorted)-1)
	lo := int(rank)
	hi := lo + 1
	if hi >= len(sorted) {
		return sorted[lo]
	}
	frac := rank - float64(lo)
	return sorted[lo]*(1-frac) + sorted[hi]*frac
}

func avg(s []float64) float64 {
	if len(s) == 0 {
		return 0
	}
	var sum float64
	for _, v := range s {
		sum += v
	}
	return sum / float64(len(s))
}

func sortedCopy(s []float64) []float64 {
	out := append([]float64(nil), s...)
	sort.Float64s(out)
	return out
}

// Snapshot returns the current metrics report with P50/P95 percentiles
// (R5.6 requires percentiles as well as averages).
func (m *Metrics) Snapshot() MetricsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	wake := sortedCopy(m.wakeLatMs)
	dec := sortedCopy(m.decisionLatMs)
	apply := sortedCopy(m.applyLatMs)
	actions := make(map[string]int, len(m.actionsByType))
	for k, v := range m.actionsByType {
		actions[k] = v
	}
	recips := make(map[string]int, len(m.notesByRecipient))
	for k, v := range m.notesByRecipient {
		recips[k] = v
	}
	return MetricsSnapshot{
		Commits:              m.commits,
		LLMCalls:             m.llmCalls,
		TokensIn:             m.tokensIn,
		TokensOut:            m.tokensOut,
		CostUSD:              m.costUSD,
		ValidationRetries:    m.validationRetries,
		ProcessErrors:        m.processErrors,
		RecoveryAttempts:     m.recoveryAttempts,
		ApplyDuplicates:      m.applyDuplicates,
		WakeLatencyP50Ms:     percentile(wake, 50),
		WakeLatencyP95Ms:     percentile(wake, 95),
		WakeLatencyAvgMs:     avg(m.wakeLatMs),
		DecisionLatencyP50Ms: percentile(dec, 50),
		DecisionLatencyP95Ms: percentile(dec, 95),
		DecisionLatencyAvgMs: avg(m.decisionLatMs),
		ApplyLatencyP50Ms:    percentile(apply, 50),
		ApplyLatencyP95Ms:    percentile(apply, 95),
		ApplyLatencyAvgMs:    avg(m.applyLatMs),
		ActionsByType:        actions,
		NotesSentByRecipient: recips,
	}
}

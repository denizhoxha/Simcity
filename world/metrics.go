package world

import (
	"sort"
	"sync"
	"time"

	"corridor/types"
)

// Metrics collects cost and latency quantities per session: LLM
// calls and tokens, event-to-wake-up latency (push path), decision
// latency, action-persistence latency, validation retries, errors and
// recovery attempts. Percentiles (P50/P95) are reported alongside
// averages.
type Metrics struct {
	mu sync.Mutex

	commits           int
	wakeSignalsSent   int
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
	actionsByType     map[string]int // action name -> applied count (additive visibility)
	notesByRecipient  map[string]int // recipient name -> private note+whisper count

	// Bounded consolidation accounting: reported
	// SEPARATELY from decision calls.
	memoryEntries       int
	memorySupersessions int
	consolidationCalls  int
	consolidationTokens int
	consolidationLatMs  []float64

	// Additive design-v2 counters (section 6).
	retrievalCandidates      int
	retrievalSelected        int
	privateTextLeaks         int
	carryoverEntriesAppended int

	// Session-end pass outcomes per agent: every outcome is
	// visible, never silent.
	endPassRan           int
	endPassNothingToDo   int
	endPassSkippedBudget int
	endPassFailed        int
	endPassTimeout       int
	endPassRepaired      int

	// Carryover path counters: which path produced each
	// session-end carryover entry, and how many entries a prompt render
	// had to leave out.
	carryoverDistilled     int
	carryoverFallback      int
	carryoverRenderOmitted int

	// Goal-based ending counters: recorded when the
	// goal is reached and while closing turns run.
	goalReached          bool
	goalReachedStateSeq  int64
	goalEndorsers        []string
	llmCallsAtGoal       int
	eventsAtGoal         int64
	goalBestEndorsements int
	closingTurnsRun      int
	closingTurnsSkipped  int

	// Human participant counters: nil until a human acts or is addressed,
	// so a session without a human writes no "human" block.
	human *humanCounters
}

type humanCounters struct {
	actions     map[string]int
	addressed   int
	addressedBy map[string]int
	opened      int
	answered    int
	passed      int
	timedOut    int
	left        int
	waitSec     []float64
}

func (m *Metrics) humanLocked() *humanCounters {
	if m.human == nil {
		m.human = &humanCounters{actions: map[string]int{}, addressedBy: map[string]int{}}
	}
	return m.human
}

func (m *Metrics) recordHumanAction(a types.ActionType) {
	m.mu.Lock()
	m.humanLocked().actions[string(a)]++
	m.mu.Unlock()
}

func (m *Metrics) recordHumanAddressed(by string) {
	m.mu.Lock()
	hc := m.humanLocked()
	hc.addressed++
	hc.addressedBy[by]++
	m.mu.Unlock()
}

func (m *Metrics) recordWaitOpened() {
	m.mu.Lock()
	m.humanLocked().opened++
	m.mu.Unlock()
}

func (m *Metrics) recordWaitClosed(reason string, waited time.Duration) {
	m.mu.Lock()
	hc := m.humanLocked()
	switch reason {
	case types.WaitAnswered:
		hc.answered++
	case types.WaitPassed:
		hc.passed++
	case types.WaitTimedOut:
		hc.timedOut++
	case types.WaitLeft:
		hc.left++
	}
	hc.waitSec = append(hc.waitSec, waited.Seconds())
	m.mu.Unlock()
}

// HumanMetrics reports how a human participant took part: actions by
// type, how often agents named them (and who), and how the courtesy
// waits ended.
type HumanMetrics struct {
	Actions        map[string]int `json:"human_actions"`
	Addressed      int            `json:"human_addressed"`
	AddressedBy    map[string]int `json:"human_addressed_by"`
	WaitsOpened    int            `json:"waits_opened"`
	WaitsAnswered  int            `json:"waits_answered"`
	WaitsPassed    int            `json:"waits_passed"`
	WaitsTimedOut  int            `json:"waits_timed_out"`
	WaitsLeft      int            `json:"waits_left"`
	WaitSecondsP50 float64        `json:"wait_seconds_p50"`
}

// MetricsSnapshot is a point-in-time metrics report.
type MetricsSnapshot struct {
	Commits int `json:"commits"`
	// WakeSignalsSent counts wake-up signals dispatched (one per target
	// per committed event). Additive to the metrics schema.
	WakeSignalsSent      int     `json:"wake_signals_sent"`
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
	// whisper/change_state/wait/stop). Additive to the metrics schema.
	ActionsByType map[string]int `json:"actions_by_type"`
	// NotesSentByRecipient counts private note+whisper messages per
	// recipient. Additive to the metrics schema.
	NotesSentByRecipient map[string]int `json:"notes_sent_by_recipient"`
	// Memory keys: additive to the metrics schema.
	// Consolidation is reported SEPARATELY from decision calls (llm_calls
	// counts decision calls only).
	MemoryEntriesTotal       int     `json:"memory_entries_total"`
	MemoryConsolidations     int     `json:"memory_consolidations"`
	MemorySupersessions      int     `json:"memory_supersessions"`
	ConsolidationTokens      int     `json:"consolidation_tokens"`
	ConsolidationLatP50Ms    float64 `json:"consolidation_latency_p50_ms"`
	ConsolidationLatP95Ms    float64 `json:"consolidation_latency_p95_ms"`
	CarryoverEntriesAppended int     `json:"carryover_entries_appended"`
	RetrievalCandidates      int     `json:"retrieval_candidates"`
	RetrievalSelected        int     `json:"retrieval_selected"`
	PrivateTextLeaks         int     `json:"private_text_leaks"`
	// End-pass outcomes: additive to the metrics schema.
	EndPassRan           int `json:"end_pass_ran"`
	EndPassNothingToDo   int `json:"end_pass_nothing_to_do"`
	EndPassSkippedBudget int `json:"end_pass_skipped_budget"`
	EndPassFailed        int `json:"end_pass_failed"`
	EndPassTimeout       int `json:"end_pass_timeout"`
	// EndPassRepaired counts end-pass steps whose invalid answer was
	// repaired by the one repair attempt; end_pass_failed keeps counting
	// steps that failed after the repair.
	EndPassRepaired int `json:"end_pass_repaired"`
	// Carryover paths: additive to the metrics schema.
	CarryoverDistilled     int `json:"carryover_distilled"`
	CarryoverFallback      int `json:"carryover_fallback"`
	CarryoverRenderOmitted int `json:"carryover_render_omitted"`
	// Goal-based ending: additive to the metrics schema,
	// omitted when no goal is configured (or the value is zero) so the
	// existing fields and a goal-less session's metrics.json are
	// unchanged. goal_best_endorsements is the "how far did we get"
	// figure for sessions that ended with the goal unmet.
	GoalReached          bool     `json:"goal_reached,omitempty"`
	GoalReachedStateSeq  int64    `json:"goal_reached_state_seq,omitempty"`
	GoalEndorsers        []string `json:"goal_endorsers,omitempty"`
	LLMCallsAtGoal       int      `json:"llm_calls_at_goal,omitempty"`
	EventsAtGoal         int64    `json:"events_at_goal,omitempty"`
	GoalBestEndorsements int      `json:"goal_best_endorsements,omitempty"`
	ClosingTurnsRun      int      `json:"closing_turns_run,omitempty"`
	ClosingTurnsSkipped  int      `json:"closing_turns_skipped,omitempty"`
	// Human participant: omitted in sessions without one.
	Human *HumanMetrics `json:"human,omitempty"`
}

func (m *Metrics) recordCommit() {
	m.mu.Lock()
	m.commits++
	m.mu.Unlock()
}

// recordWakeSignals counts wake-up signals dispatched for one event.
func (m *Metrics) recordWakeSignals(n int) {
	m.mu.Lock()
	m.wakeSignalsSent += n
	m.mu.Unlock()
}

// recordWakeLatency records event-to-wake latency (measured
// separately from LLM decision latency). Nanosecond resolution: in-process
// wakes are sub-microsecond.
func (m *Metrics) recordWakeLatency(d time.Duration) {
	m.mu.Lock()
	m.wakeLatMs = append(m.wakeLatMs, float64(d.Nanoseconds())/1e6)
	m.mu.Unlock()
}

// recordDecisionLatency records LLM inference latency.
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

// recordMemoryEntry counts one appended memory entry; superseded notes
// whether it supersedes an earlier one.
func (m *Metrics) recordMemoryEntry(superseded bool) {
	m.mu.Lock()
	m.memoryEntries++
	if superseded {
		m.memorySupersessions++
	}
	m.mu.Unlock()
}

// RecordConsolidationUsage accounts one consolidation LLM call: tokens,
// estimated cost and latency, against the session budget and in
// metrics SEPARATELY from decision calls.
func (m *Metrics) recordConsolidation(in, out int, cost float64, latency time.Duration) {
	m.mu.Lock()
	m.consolidationCalls++
	m.consolidationTokens += in + out
	m.consolidationLatMs = append(m.consolidationLatMs, float64(latency.Nanoseconds())/1e6)
	m.mu.Unlock()
}

func (m *Metrics) recordRetrieval(candidates, selected int) {
	m.mu.Lock()
	m.retrievalCandidates += candidates
	m.retrievalSelected += selected
	m.mu.Unlock()
}

func (m *Metrics) recordPrivateTextLeak() {
	m.mu.Lock()
	m.privateTextLeaks++
	m.mu.Unlock()
}

func (m *Metrics) recordCarryoverAppended(n int) {
	m.mu.Lock()
	m.carryoverEntriesAppended += n
	m.mu.Unlock()
}

// recordEndPass counts one session-end-pass outcome.
func (m *Metrics) recordEndPass(outcome string) {
	m.mu.Lock()
	switch outcome {
	case "ran":
		m.endPassRan++
	case "nothing_to_do":
		m.endPassNothingToDo++
	case "skipped_budget":
		m.endPassSkippedBudget++
	case "failed":
		m.endPassFailed++
	case "timeout":
		m.endPassTimeout++
	}
	m.mu.Unlock()
}

// recordEndPassRepaired counts one end-pass step rescued by the repair
// attempt.
func (m *Metrics) recordEndPassRepaired() {
	m.mu.Lock()
	m.endPassRepaired++
	m.mu.Unlock()
}

// recordCarryoverPath counts which path produced a session-end carryover
// entry.
func (m *Metrics) recordCarryoverPath(distilled bool) {
	m.mu.Lock()
	if distilled {
		m.carryoverDistilled++
	} else {
		m.carryoverFallback++
	}
	m.mu.Unlock()
}

// recordCarryoverOmitted counts carryover entries a prompt render had to
// leave out of the section.
func (m *Metrics) recordCarryoverOmitted(n int) {
	m.mu.Lock()
	m.carryoverRenderOmitted += n
	m.mu.Unlock()
}

// recordGoalBest tracks the most endorsers seen for the current goal
// value (the "goal not reached" progress figure).
func (m *Metrics) recordGoalBest(n int) {
	m.mu.Lock()
	if n > m.goalBestEndorsements {
		m.goalBestEndorsements = n
	}
	m.mu.Unlock()
}

// recordGoalReached records the goal_reached position: the anchoring
// state sequence, the endorsers, and the budget position at the goal.
func (m *Metrics) recordGoalReached(stateSeq int64, endorsers []string, llmCalls int, events int64) {
	m.mu.Lock()
	m.goalReached = true
	m.goalReachedStateSeq = stateSeq
	m.goalEndorsers = append([]string(nil), endorsers...)
	m.llmCallsAtGoal = llmCalls
	m.eventsAtGoal = events
	m.mu.Unlock()
}

// recordClosingTurnRun counts one closing-turn decision cycle that ran.
func (m *Metrics) recordClosingTurnRun() {
	m.mu.Lock()
	m.closingTurnsRun++
	m.mu.Unlock()
}

// recordClosingTurnSkipped counts one closing turn a budget refused.
func (m *Metrics) recordClosingTurnSkipped() {
	m.mu.Lock()
	m.closingTurnsSkipped++
	m.mu.Unlock()
}

// recordAction counts one successfully applied action (private-channel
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
// (requires percentiles as well as averages).
func (m *Metrics) Snapshot() MetricsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	wake := sortedCopy(m.wakeLatMs)
	dec := sortedCopy(m.decisionLatMs)
	apply := sortedCopy(m.applyLatMs)
	cons := sortedCopy(m.consolidationLatMs)
	actions := make(map[string]int, len(m.actionsByType))
	for k, v := range m.actionsByType {
		actions[k] = v
	}
	recips := make(map[string]int, len(m.notesByRecipient))
	for k, v := range m.notesByRecipient {
		recips[k] = v
	}
	var human *HumanMetrics
	if hc := m.human; hc != nil {
		human = &HumanMetrics{
			Actions:        map[string]int{},
			Addressed:      hc.addressed,
			AddressedBy:    map[string]int{},
			WaitsOpened:    hc.opened,
			WaitsAnswered:  hc.answered,
			WaitsPassed:    hc.passed,
			WaitsTimedOut:  hc.timedOut,
			WaitsLeft:      hc.left,
			WaitSecondsP50: percentile(sortedCopy(hc.waitSec), 50),
		}
		for k, v := range hc.actions {
			human.Actions[k] = v
		}
		for k, v := range hc.addressedBy {
			human.AddressedBy[k] = v
		}
	}
	return MetricsSnapshot{
		Human:                    human,
		Commits:                  m.commits,
		WakeSignalsSent:          m.wakeSignalsSent,
		LLMCalls:                 m.llmCalls,
		TokensIn:                 m.tokensIn,
		TokensOut:                m.tokensOut,
		CostUSD:                  m.costUSD,
		ValidationRetries:        m.validationRetries,
		ProcessErrors:            m.processErrors,
		RecoveryAttempts:         m.recoveryAttempts,
		ApplyDuplicates:          m.applyDuplicates,
		WakeLatencyP50Ms:         percentile(wake, 50),
		WakeLatencyP95Ms:         percentile(wake, 95),
		WakeLatencyAvgMs:         avg(m.wakeLatMs),
		DecisionLatencyP50Ms:     percentile(dec, 50),
		DecisionLatencyP95Ms:     percentile(dec, 95),
		DecisionLatencyAvgMs:     avg(m.decisionLatMs),
		ApplyLatencyP50Ms:        percentile(apply, 50),
		ApplyLatencyP95Ms:        percentile(apply, 95),
		ApplyLatencyAvgMs:        avg(m.applyLatMs),
		ActionsByType:            actions,
		NotesSentByRecipient:     recips,
		MemoryEntriesTotal:       m.memoryEntries,
		MemoryConsolidations:     m.consolidationCalls,
		MemorySupersessions:      m.memorySupersessions,
		ConsolidationTokens:      m.consolidationTokens,
		ConsolidationLatP50Ms:    percentile(cons, 50),
		ConsolidationLatP95Ms:    percentile(cons, 95),
		CarryoverEntriesAppended: m.carryoverEntriesAppended,
		RetrievalCandidates:      m.retrievalCandidates,
		RetrievalSelected:        m.retrievalSelected,
		PrivateTextLeaks:         m.privateTextLeaks,
		EndPassRan:               m.endPassRan,
		EndPassNothingToDo:       m.endPassNothingToDo,
		EndPassSkippedBudget:     m.endPassSkippedBudget,
		EndPassFailed:            m.endPassFailed,
		EndPassTimeout:           m.endPassTimeout,
		EndPassRepaired:          m.endPassRepaired,
		CarryoverDistilled:       m.carryoverDistilled,
		CarryoverFallback:        m.carryoverFallback,
		CarryoverRenderOmitted:   m.carryoverRenderOmitted,
		GoalReached:              m.goalReached,
		GoalReachedStateSeq:      m.goalReachedStateSeq,
		GoalEndorsers:            append([]string(nil), m.goalEndorsers...),
		LLMCallsAtGoal:           m.llmCallsAtGoal,
		EventsAtGoal:             m.eventsAtGoal,
		GoalBestEndorsements:     m.goalBestEndorsements,
		ClosingTurnsRun:          m.closingTurnsRun,
		ClosingTurnsSkipped:      m.closingTurnsSkipped,
	}
}

package types

// SessionState is the session lifecycle state (R2.8).
//
//	RUNNING -> PAUSED -> RUNNING
//	RUNNING -> COMPLETED
//	PAUSED  -> COMPLETED (operator-initiated)
//
// Transitions are recorded as durable lifecycle events; recovery re-enters
// the documented state and resumes from persisted progress (R6.1).
type SessionState string

const (
	SessionRunning   SessionState = "RUNNING"
	SessionPaused    SessionState = "PAUSED"
	SessionCompleted SessionState = "COMPLETED"
)

// ValidSessionTransition enforces the R2.8 state machine.
func ValidSessionTransition(from, to SessionState) bool {
	switch from {
	case SessionRunning:
		return to == SessionPaused || to == SessionCompleted
	case SessionPaused:
		return to == SessionRunning || to == SessionCompleted
	default:
		return false // COMPLETED is terminal
	}
}

// AgentState is the agent lifecycle state (R2.9).
//
//	ACTIVE:  running decision cycles.
//	WAITING: voluntarily suspended (wait/timed sleep); woken by relevant events.
//	STOPPED: agent-decided termination (R6.2). Terminal.
//	FAILED:  terminal after bounded retry exhaustion (R6.1); requires
//	         inspection, does not silently resume.
type AgentState string

const (
	AgentActive  AgentState = "ACTIVE"
	AgentWaiting AgentState = "WAITING"
	AgentStopped AgentState = "STOPPED"
	AgentFailed  AgentState = "FAILED"
)

// ValidAgentTransition enforces the R2.9 state machine. STOPPED and
// FAILED are terminal. A WAITING agent does not prevent session completion.
func ValidAgentTransition(from, to AgentState) bool {
	switch from {
	case AgentActive:
		return to == AgentWaiting || to == AgentStopped || to == AgentFailed
	case AgentWaiting:
		return to == AgentActive || to == AgentStopped || to == AgentFailed
	default:
		return false
	}
}

// AgentTerminal reports whether the state is terminal (R2.9).
func (s AgentState) AgentTerminal() bool { return s == AgentStopped || s == AgentFailed }

// ProcessingStage is the durable crash-safe processing lifecycle (R3.6):
//
//	EVENTS_READ -> DECISION_CREATED -> DECISION_PERSISTED
//	-> ACTION_APPLIED -> CURSOR_ADVANCED
type ProcessingStage string

const (
	StageEventsRead        ProcessingStage = "EVENTS_READ"
	StageDecisionCreated   ProcessingStage = "DECISION_CREATED"
	StageDecisionPersisted ProcessingStage = "DECISION_PERSISTED"
	StageActionApplied     ProcessingStage = "ACTION_APPLIED"
	StageCursorAdvanced    ProcessingStage = "CURSOR_ADVANCED"
)

var stageOrder = map[ProcessingStage]int{
	StageEventsRead:        1,
	StageDecisionCreated:   2,
	StageDecisionPersisted: 3,
	StageActionApplied:     4,
	StageCursorAdvanced:    5,
}

// Rank orders stages for recovery comparisons.
func (s ProcessingStage) Rank() int { return stageOrder[s] }

// AtLeast reports whether s is at or past other in the lifecycle.
func (s ProcessingStage) AtLeast(other ProcessingStage) bool { return s.Rank() >= other.Rank() }

// Budgets are session execution budgets (R5.6). They are enforced, not
// advisory: exhausting a budget triggers the safety cap (R6.2). Zero means
// unlimited for that quantity.
type Budgets struct {
	MaxLLMCalls     int     `json:"max_llm_calls"`
	MaxTokens       int     `json:"max_tokens"`
	MaxCostUSD      float64 `json:"max_cost_usd"`
	MaxWallClockSec float64 `json:"max_wall_clock_sec"`
}

// ModelSettings are the per-agent model configuration captured in
// checkpoints (R4.3) and session config.
type ModelSettings struct {
	Model         string  `json:"model"`
	Temperature   float64 `json:"temperature"`
	PromptVersion string  `json:"prompt_version"`
	ConfigVersion string  `json:"config_version"`
}

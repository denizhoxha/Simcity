package types

import (
	"encoding/json"
	"time"
)

// ActionType is the agent decision vocabulary (R2.3): exactly one action
// per decision, strict versioned JSON schema.
type ActionType string

const (
	ActionSay         ActionType = "say"
	ActionNote        ActionType = "note"
	ActionWhisper     ActionType = "whisper"
	ActionChangeState ActionType = "change_state"
	ActionWait        ActionType = "wait"
	ActionStop        ActionType = "stop"
)

// Action is the wire form an LLM must return (R2.3):
//
//	{"schema_version":1,"action":"say","text":"..."}
//	{"schema_version":1,"action":"note","to":"<agent>","text":"..."}
//	{"schema_version":1,"action":"whisper","to":"<agent>","text":"..."}
//	{"schema_version":1,"action":"change_state","key":"k","value":<any>}
//	{"schema_version":1,"action":"wait","sleep_ms":0}
//	{"schema_version":1,"action":"stop"}
type Action struct {
	SchemaVersion int             `json:"schema_version"`
	Action        ActionType      `json:"action"`
	Text          string          `json:"text,omitempty"`     // say, note, whisper
	To            string          `json:"to,omitempty"`       // note, whisper
	Key           string          `json:"key,omitempty"`      // change_state
	Value         json.RawMessage `json:"value,omitempty"`    // change_state
	SleepMS       int64           `json:"sleep_ms,omitempty"` // wait (agent-controlled, SQ-02)
}

// ValidationResult records deterministic validation outcomes (R4.4,
// R5.3). LLM-based checks are a deferred hook (M4), never the sole
// privacy enforcement.
type ValidationResult struct {
	OK       bool     `json:"ok"`
	Attempts int      `json:"attempts"`
	Errors   []string `json:"errors,omitempty"`
	Fallback bool     `json:"fallback,omitempty"` // safe-path wait used after repair exhaustion
}

// Decision is the durable decision record (R2.3, R3.6). It carries a
// unique decision_id and action_id, the validated action, triggering event
// IDs / cursor ranges, lifecycle stage, and model metadata.
type Decision struct {
	DecisionID    string            `json:"decision_id"`
	ActionID      string            `json:"action_id"` // stable; idempotency key for action application
	SessionID     string            `json:"session_id"`
	AgentID       string            `json:"agent_id"`
	Action        Action            `json:"action"`
	TriggerEvents []string          `json:"trigger_events,omitempty"`
	CursorRanges  []CursorRange     `json:"cursor_ranges,omitempty"`
	Stage         ProcessingStage   `json:"stage"`
	Validation    *ValidationResult `json:"validation,omitempty"`
	Failed        string            `json:"failed,omitempty"` // terminal apply rejection (R3.11 reject policy)
	Model         string            `json:"model,omitempty"`
	PromptVersion string            `json:"prompt_version,omitempty"`
	ConfigVersion string            `json:"config_version,omitempty"`
	TokensIn      int               `json:"tokens_in,omitempty"`
	TokensOut     int               `json:"tokens_out,omitempty"`
	LatencyMS     int64             `json:"latency_ms,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
	SchemaVersion int               `json:"schema_version"`
}

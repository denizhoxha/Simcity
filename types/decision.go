package types

import (
	"encoding/json"
	"time"
)

// ActionType is the agent decision vocabulary: exactly one action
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

// ActionSchemaVersion is the current action schema version. Version 2
// adds the optional "room" argument of say (the room a message is
// spoken in); the version-1 form — every action without "room" — stays
// valid and is still accepted.
const ActionSchemaVersion = 2

// AcceptableActionSchemaVersions lists the accepted action schema
// versions: the old form is kept, never silently reinterpreted.
var AcceptableActionSchemaVersions = []int{1, ActionSchemaVersion}

// Action is the wire form an LLM must return:
//
//	{"schema_version":2,"action":"say","text":"...","room":"cabinet"}
//	{"schema_version":2,"action":"note","to":"<agent>","text":"..."}
//	{"schema_version":2,"action":"whisper","to":"<agent>","text":"..."}
//	{"schema_version":2,"action":"change_state","key":"k","value":<any>}
//	{"schema_version":2,"action":"wait","sleep_ms":0}
//	{"schema_version":2,"action":"stop"}
//
// The version-1 form (no "room" field) is still accepted; "room" is
// optional on say and names the room the message is spoken in.
type Action struct {
	SchemaVersion int             `json:"schema_version"`
	Action        ActionType      `json:"action"`
	Text          string          `json:"text,omitempty"`     // say, note, whisper
	To            string          `json:"to,omitempty"`       // note, whisper
	Room          string          `json:"room,omitempty"`     // say: the room to speak in
	Key           string          `json:"key,omitempty"`      // change_state
	Value         json.RawMessage `json:"value,omitempty"`    // change_state
	SleepMS       int64           `json:"sleep_ms,omitempty"` // wait (agent-controlled, SQ-02)
}

// ValidationResult records deterministic validation outcomes. LLM-based checks are a deferred hook, never the sole
// privacy enforcement.
type ValidationResult struct {
	OK       bool     `json:"ok"`
	Attempts int      `json:"attempts"`
	Errors   []string `json:"errors,omitempty"`
	Fallback bool     `json:"fallback,omitempty"` // safe-path wait used after repair exhaustion
}

// Decision is the durable decision record. It carries a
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
	Failed        string            `json:"failed,omitempty"` // terminal apply rejection (reject policy)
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

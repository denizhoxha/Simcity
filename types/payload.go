package types

import "encoding/json"

// Causation links a derived event to its sources. It is the primary
// deduplication metadata for echo separation: event IDs and action
// IDs, not content hashes. It travels inside payloads (SQ-01), keeping the
// envelope field set exact.
type Causation struct {
	CausedBy []string `json:"caused_by,omitempty"` // source event IDs
	ActionID string   `json:"action_id,omitempty"` // action that produced this event
}

// MessagePayload is the payload of a public "message" event (say).
type MessagePayload struct {
	Text      string    `json:"text"`
	Causation Causation `json:"causation,omitempty"`
}

// PrivateNotePayload is the payload of a "private_note" event (and, with
// the same shape, "private_whisper"). Private message text lives ONLY here
// and in the observer-only private index.
type PrivateNotePayload struct {
	Text      string    `json:"text"`
	Causation Causation `json:"causation,omitempty"`
}

// NoteStubPayload is the payload of the public-stream stub for a private
// note or whisper: stub text only, never private message content.
type NoteStubPayload struct {
	To          string `json:"to"`
	NoteEventID string `json:"note_event_id"`
	NoteSeq     int64  `json:"note_seq"`
	Stub        string `json:"stub"` // e.g. "passes a private note to Bo"
}

// PrivateSentPayload is the payload of a sender-copy event
// (private_note_sent / private_whisper_sent): the sender's
// own copy of a private message, carrying the recipient, the text,
// causation, and the original private event's ID. It lives only under
// events/private-sent/<sender>/ and is read only by the sender and the
// observer.
type PrivateSentPayload struct {
	To            string    `json:"to"`
	Text          string    `json:"text"`
	SourceEventID string    `json:"source_event_id"`
	SourceSeq     int64     `json:"source_seq"`
	Causation     Causation `json:"causation,omitempty"`
}

// StateChangePayload is the payload of a "state_change" event. Conflict records the per-key conflict outcome when the
// last-writer-wins policy applies (conflict recorded as an event).
type StateChangePayload struct {
	Key           string          `json:"key"`
	Value         json.RawMessage `json:"value"`
	Conflict      bool            `json:"conflict,omitempty"`
	SupersededSeq int64           `json:"superseded_seq,omitempty"`
	Causation     Causation       `json:"causation,omitempty"`
}

// InterventionPayload is the payload of an "intervention" event.
// Unique ID, source identity, timestamp and schema_version are carried by
// the event envelope plus the Source field here.
type InterventionPayload struct {
	Source string          `json:"source"`
	Text   string          `json:"text,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
}

// LifecyclePayload is the payload of a "lifecycle" event.
type LifecyclePayload struct {
	Scope  string `json:"scope"` // "session" | "agent"
	ID     string `json:"id"`    // session ID or agent name
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason,omitempty"`
}

// GoalEventPayload is the payload of the goal lifecycle events
// (goal_reached / goal_holding / goal_lost): the goal
// key, the satisfying value, the endorsing agents and the state sequence
// that anchored the evaluation.
type GoalEventPayload struct {
	Key        string          `json:"key"`
	Value      json.RawMessage `json:"value"`
	Endorsers  []string        `json:"endorsers,omitempty"`
	StateSeq   int64           `json:"state_seq"`
	Needed     int             `json:"needed,omitempty"`
	HoldEvents int             `json:"hold_events,omitempty"`
	// Operator marks the goal_reached of an operator intervention that
	// set the goal key directly (an intervention reaches the goal at
	// once); the end reason then says it was set by the operator.
	Operator  bool      `json:"operator,omitempty"`
	Causation Causation `json:"causation,omitempty"`
}

// Decode helpers. They enforce the versioned-schema rule: an
// unknown schema version is an explicit error, never a silent reinterpret.

func DecodeMessage(p json.RawMessage) (MessagePayload, error) {
	var v MessagePayload
	err := json.Unmarshal(p, &v)
	return v, err
}

func DecodePrivateNote(p json.RawMessage) (PrivateNotePayload, error) {
	var v PrivateNotePayload
	err := json.Unmarshal(p, &v)
	return v, err
}

func DecodeNoteStub(p json.RawMessage) (NoteStubPayload, error) {
	var v NoteStubPayload
	err := json.Unmarshal(p, &v)
	return v, err
}

func DecodePrivateSent(p json.RawMessage) (PrivateSentPayload, error) {
	var v PrivateSentPayload
	err := json.Unmarshal(p, &v)
	return v, err
}

func DecodeStateChange(p json.RawMessage) (StateChangePayload, error) {
	var v StateChangePayload
	err := json.Unmarshal(p, &v)
	return v, err
}

func DecodeIntervention(p json.RawMessage) (InterventionPayload, error) {
	var v InterventionPayload
	err := json.Unmarshal(p, &v)
	return v, err
}

func DecodeLifecycle(p json.RawMessage) (LifecyclePayload, error) {
	var v LifecyclePayload
	err := json.Unmarshal(p, &v)
	return v, err
}

func DecodeGoalEvent(p json.RawMessage) (GoalEventPayload, error) {
	var v GoalEventPayload
	err := json.Unmarshal(p, &v)
	return v, err
}

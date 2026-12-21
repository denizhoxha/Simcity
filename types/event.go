// Package types is the shared kernel: event envelope, decision
// records, lifecycle enums, personas, checkpoints. It has no dependencies
// on any other corridor module.
package types

import (
	"encoding/json"
	"strings"
	"time"
)

// SchemaVersion is the current version of the event/decision/checkpoint
// schemas. Readers MUST handle older versions per the
// documented migration policy: an unknown version is rejected explicitly,
// never silently reinterpreted (no silent format changes).
const SchemaVersion = 1

// StreamID identifies an immutable event stream within a session.
type StreamID string

const (
	StreamPublic        StreamID = "public"
	StreamState         StreamID = "state"
	StreamInterventions StreamID = "interventions"
)

const privatePrefix = "private:"

// IsPrivate reports whether s addresses a per-recipient private stream
// ("private:<recipient>").
func IsPrivate(s StreamID) bool { return strings.HasPrefix(string(s), privatePrefix) }

// PrivateStream returns the private stream ID for a recipient.
func PrivateStream(recipient string) StreamID { return StreamID(privatePrefix + recipient) }

// PrivateRecipient extracts the recipient from a private stream ID.
func PrivateRecipient(s StreamID) (string, bool) {
	if !IsPrivate(s) {
		return "", false
	}
	return string(s)[len(privatePrefix):], true
}

// privateSentPrefix addresses the sender-copy streams (an addition
// to the object layout):
// "private-sent:<sender>" holds a copy of every private message the
// sender committed, so the sender can see its own sent text later.
const privateSentPrefix = "private-sent:"

// IsPrivateSent reports whether s addresses a per-sender private-sent
// stream ("private-sent:<sender>").
func IsPrivateSent(s StreamID) bool { return strings.HasPrefix(string(s), privateSentPrefix) }

// PrivateSentStream returns the private-sent stream ID for a sender.
func PrivateSentStream(sender string) StreamID { return StreamID(privateSentPrefix + sender) }

// PrivateSentSender extracts the sender from a private-sent stream ID.
func PrivateSentSender(s StreamID) (string, bool) {
	if !IsPrivateSent(s) {
		return "", false
	}
	return string(s)[len(privateSentPrefix):], true
}

// roomPrefix addresses a room stream: every room except the lobby has
// its own stream under events/rooms/<room>/; the lobby IS the existing
// public stream and keeps the stream id "public".
const roomPrefix = "room:"

// IsRoom reports whether s addresses a room stream ("room:<room>").
func IsRoom(s StreamID) bool { return strings.HasPrefix(string(s), roomPrefix) }

// RoomStream returns the stream id of a room other than the lobby.
func RoomStream(roomID string) StreamID { return StreamID(roomPrefix + roomID) }

// RoomIDFromStream extracts the room id from a room stream id.
func RoomIDFromStream(s StreamID) (string, bool) {
	if !IsRoom(s) {
		return "", false
	}
	return string(s)[len(roomPrefix):], true
}

// Slug is the filesystem-safe stream path component (layout).
func (s StreamID) Slug() string {
	if r, ok := PrivateRecipient(s); ok {
		return "private/" + sanitizePathComponent(r)
	}
	if r, ok := PrivateSentSender(s); ok {
		return "private-sent/" + sanitizePathComponent(r)
	}
	if r, ok := RoomIDFromStream(s); ok {
		return "rooms/" + sanitizePathComponent(r)
	}
	return string(s)
}

func sanitizePathComponent(s string) string {
	return strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(s)
}

// EventType enumerates durable event kinds. Unknown types are rejected by
// readers per the migration policy; the set is additive across
// schema versions.
type EventType string

const (
	EventMessage            EventType = "message"              // public say
	EventPrivateNote        EventType = "private_note"         // note action, private stream only
	EventPrivateNoteStub    EventType = "private_note_stub"    // public stub
	EventPrivateWhisper     EventType = "private_whisper"      // whisper action, private stream only
	EventPrivateWhisperStub EventType = "private_whisper_stub" // public stub
	// Sender copies: live ONLY under
	// events/private-sent/<sender>/, readable by the sender and the
	// observer; never in the public transcript or any other agent's reads.
	EventPrivateNoteSent    EventType = "private_note_sent"    // note action, sender copy
	EventPrivateWhisperSent EventType = "private_whisper_sent" // whisper action, sender copy
	EventStateChange        EventType = "state_change"         // world-state mutation
	EventIntervention       EventType = "intervention"         // external injection
	EventLifecycle          EventType = "lifecycle"            // session/agent lifecycle
	// Goal-based ending: durable goal lifecycle events.
	// Control plane like EventLifecycle — they wake no agent.
	EventGoalReached EventType = "goal_reached" // the session goal holds; the session will end
	EventGoalHolding EventType = "goal_holding" // the goal holds, waiting out hold_events
	EventGoalLost    EventType = "goal_lost"    // the goal was lost during a hold; the session continues
	// Courtesy wait for a human participant, committed to the room's
	// stream: the room waits for the person an agent addressed by name.
	// Control plane: waiting_for wakes nobody; wait_closed wakes the
	// room's agents so the conversation carries on.
	EventWaitingFor EventType = "waiting_for"
	EventWaitClosed EventType = "wait_closed"
)

// IsWaitEventType reports whether t is one of the courtesy wait events.
func IsWaitEventType(t EventType) bool {
	return t == EventWaitingFor || t == EventWaitClosed
}

// IsGoalEventType reports whether t is one of the goal lifecycle events.
func IsGoalEventType(t EventType) bool {
	switch t {
	case EventGoalReached, EventGoalHolding, EventGoalLost:
		return true
	}
	return false
}

// KnownEventType reports whether t is a recognized event type.
func KnownEventType(t EventType) bool {
	switch t {
	case EventMessage, EventPrivateNote, EventPrivateNoteStub,
		EventPrivateWhisper, EventPrivateWhisperStub,
		EventPrivateNoteSent, EventPrivateWhisperSent,
		EventStateChange, EventIntervention, EventLifecycle,
		EventGoalReached, EventGoalHolding, EventGoalLost,
		EventWaitingFor, EventWaitClosed:
		return true
	}
	return false
}

// KnownStream reports whether s is one of the stream families.
func KnownStream(s StreamID) bool {
	switch s {
	case StreamPublic, StreamState, StreamInterventions:
		return true
	default:
		return IsPrivate(s) || IsPrivateSent(s) || IsRoom(s)
	}
}

// Event is the durable event envelope. The JSON field set is
// exactly as specified; causation/source metadata for echo dedup
// lives inside Payload (see SQ-01), not as an envelope field.
type Event struct {
	EventID       string          `json:"event_id"` // globally unique (UUIDv7-derived)
	SessionID     string          `json:"session_id"`
	StreamID      StreamID        `json:"stream_id"`
	StreamSeq     int64           `json:"stream_seq"` // allocated by the world's single serialized writer
	EventType     EventType       `json:"event_type"`
	Actor         string          `json:"actor"`
	Recipient     *string         `json:"recipient"`  // null unless the event is recipient-scoped
	CreatedAt     time.Time       `json:"created_at"` // RFC3339
	SchemaVersion int             `json:"schema_version"`
	Payload       json.RawMessage `json:"payload"`
}

// Cursor is the durable per-(agent, stream) processing position.
// Seq is the last processed stream_seq; -1 means nothing processed yet.
type Cursor struct {
	AgentID string
	Stream  StreamID
	Seq     int64
}

// CursorRange records an inclusive processed range on one stream (decisions
// carry triggering event IDs or a cursor range).
type CursorRange struct {
	Stream StreamID `json:"stream"`
	From   int64    `json:"from"` // exclusive: cursor position before this cycle
	To     int64    `json:"to"`   // inclusive: highest seq consumed this cycle
}

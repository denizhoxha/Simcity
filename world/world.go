// Package world is the authoritative hub: event streams, routing,
// wake-up dispatch, world-state writes and access control. It is passive
// in deciding what agents should do but authoritative in enforcing
// world rules. The world module is the single serialized
// writer per stream; all commits and world-state mutations
// serialize on one mutex inside this module.
//
// Dependency rule: world -> queue, storage, types. Nothing imports
// upward: world never imports agents.
package world

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"corridor/queue"
	"corridor/storage"
	"corridor/types"
)

// Conflict policies for world-state writes.
const (
	PolicyLWW    = "lww"    // last-writer-wins; conflict recorded as an event
	PolicyReject = "reject" // conflicting write is rejected
)

// ErrStateConflict is returned when the per-key conflict policy is
// "reject" and the key changed after the decision's trigger batch.
var ErrStateConflict = errors.New("world: state conflict")

// SessionConfig is the durable session configuration
// (corridor-data/<session>/session.json). Subscriptions are
// reconstructed from it on restart.
type SessionConfig struct {
	SessionID      string                         `json:"session_id"`
	Topic          string                         `json:"topic"`
	CreatedAt      time.Time                      `json:"created_at"`
	Agents         []string                       `json:"agents"`
	SessionState   types.SessionState             `json:"session_state"`
	ConflictPolicy string                         `json:"conflict_policy"` // "lww" (default) | "reject"
	PrivateChannel bool                           `json:"private_channel"`
	Budgets        types.Budgets                  `json:"budgets"`
	Subscriptions  map[string][]string            `json:"subscriptions"` // agent -> keys; missing/"*" = all
	ModelSettings  map[string]types.ModelSettings `json:"model_settings"`
	PromptVersion  string                         `json:"prompt_version"`
	// PromptBudget records the prompt budget / retrieval scoring config.
	// Zero in configs written before this field
	// existed; readers fall back to the documented defaults.
	PromptBudget types.PromptBudgetConfig `json:"prompt_budget,omitempty"`
	// Carryover opts the session into cross-session agent memory
	// (off by default). CarryoverVersions records, per
	// agent, the version (last memory_id, "" when the file did not
	// exist) of <data-dir>/memory/<agent>/carryover.jsonl at session
	// start, so runs are independent and comparable.
	Carryover         bool              `json:"carryover,omitempty"`
	CarryoverVersions map[string]string `json:"carryover_versions,omitempty"`
	// Goal is the optional goal-based ending condition:
	// nil when no goal is configured — such a session behaves exactly as
	// before (endless, or ended by the caps). A session without a
	// goal writes no "goal" field.
	Goal *types.GoalConfig `json:"goal,omitempty"`
	// Rooms is the static room declaration for a NEW session; nil means
	// one shared room (the lobby) with every agent a member. Rooms never
	// change during a session; on resume the stored declaration wins.
	Rooms *types.RoomsConfig `json:"rooms,omitempty"`
	// Humans are the session's human seats: participants that are
	// people, acting through the session inbox. A session without one
	// writes no "humans" field.
	Humans []types.HumanSeat `json:"humans,omitempty"`
}

// BootstrapOptions describes a session to create or resume.
type BootstrapOptions struct {
	DataDir        string
	SessionID      string // empty -> generate from Topic
	Topic          string
	Agents         []string
	ConflictPolicy string
	PrivateChannel bool
	Budgets        types.Budgets
	Subscriptions  map[string][]string
	ModelSettings  map[string]types.ModelSettings
	PromptVersion  string
	PromptBudget   types.PromptBudgetConfig
	// Carryover opts the session into cross-session memory; only
	// applies to a NEW session (resumes read the durable config).
	Carryover bool
	// Goal is the unresolved goal input for a NEW session; it is
	// resolved (endorsements, defaults) against the agent list at
	// creation. On resume the stored goal is authoritative and this is
	// ignored.
	Goal *types.GoalInput
	// Rooms is the static room declaration for a NEW session; nil =
	// one shared room with every agent a member. On resume the stored
	// declaration is authoritative and this is ignored.
	Rooms *types.RoomsConfig
	// Humans are the human seats of a NEW session; on resume the stored
	// seats are authoritative and this is ignored.
	Humans []types.HumanSeat
}

// BootstrapSession creates or resumes a session: it opens the filesystem
// store rooted at DataDir, loads or writes session.json, rebuilds
// stream counters and indexes from durable events (startup
// reconciliation), and returns the hub. The bool reports whether a new
// session was created (vs. resumed).
func BootstrapSession(ctx context.Context, opts BootstrapOptions, q queue.Queue) (*Hub, bool, error) {
	if opts.DataDir == "" {
		return nil, false, errors.New("world: empty data dir")
	}
	if opts.SessionID == "" {
		opts.SessionID = types.NewSessionID(opts.Topic)
	}
	store, err := storage.NewFSStore(opts.DataDir)
	if err != nil {
		return nil, false, err
	}
	records, err := storage.NewFSRecords(opts.DataDir, opts.SessionID)
	if err != nil {
		return nil, false, err
	}
	has, err := records.HasSessionConfig(ctx)
	if err != nil {
		return nil, false, err
	}
	if has {
		data, err := records.ReadSessionConfig(ctx)
		if err != nil {
			return nil, false, err
		}
		var cfg SessionConfig
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, false, fmt.Errorf("world: session config corrupt: %w", err)
		}
		if cfg.SessionID == "" {
			cfg.SessionID = opts.SessionID
		}
		if cfg.Goal != nil {
			if err := types.ValidateGoalConfig(cfg.Goal, append(append([]string{}, cfg.Agents...), types.HumanNames(cfg.Humans)...)); err != nil {
				return nil, false, err
			}
		}
		hub, err := newHub(ctx, cfg, opts.DataDir, store, records, q)
		if err != nil {
			return nil, false, err
		}
		return hub, false, nil
	}
	if len(opts.Agents) == 0 {
		return nil, false, errors.New("world: new session requires agents")
	}
	cfg := SessionConfig{
		SessionID:      opts.SessionID,
		Topic:          opts.Topic,
		CreatedAt:      time.Now().UTC(),
		Agents:         opts.Agents,
		SessionState:   types.SessionRunning,
		ConflictPolicy: opts.ConflictPolicy,
		PrivateChannel: opts.PrivateChannel,
		Budgets:        opts.Budgets,
		Subscriptions:  opts.Subscriptions,
		ModelSettings:  opts.ModelSettings,
		PromptVersion:  opts.PromptVersion,
	}
	if cfg.ConflictPolicy == "" {
		cfg.ConflictPolicy = PolicyLWW
	}
	cfg.PromptBudget = opts.PromptBudget
	cfg.Carryover = opts.Carryover
	cfg.Rooms = opts.Rooms
	for _, seat := range opts.Humans {
		seat.Normalize()
		cfg.Humans = append(cfg.Humans, seat)
	}
	if err := types.ValidateHumans(cfg.Humans, opts.Agents); err != nil {
		return nil, false, err
	}
	if opts.Goal != nil {
		// The goal majority counts every participant, humans included.
		goal, err := opts.Goal.Resolve(append(append([]string{}, opts.Agents...), types.HumanNames(cfg.Humans)...))
		if err != nil {
			return nil, false, err
		}
		cfg.Goal = &goal
	}
	if opts.Carryover {
		cfg.CarryoverVersions = map[string]string{}
		if dr := asDataRecords(store); dr != nil {
			for _, agent := range opts.Agents {
				v, err := lastCarryoverVersion(dr, agent)
				if err != nil {
					return nil, false, err
				}
				cfg.CarryoverVersions[agent] = v
			}
		}
	}
	data, err := json.MarshalIndent(&cfg, "", "  ")
	if err != nil {
		return nil, false, err
	}
	if err := records.WriteSessionConfig(ctx, data); err != nil {
		return nil, false, err
	}
	hub, err := newHub(ctx, cfg, opts.DataDir, store, records, q)
	if err != nil {
		return nil, false, err
	}
	return hub, true, nil
}

type stateEntry struct {
	Value     json.RawMessage
	Seq       int64
	CommitSeq int64 // global commit order across streams (conflict detection)
	Writer    string
	UpdatedAt time.Time
}

// PrivateIndexEntry is one observer-view entry of a private message.
// It is NEVER included in any agent's prompt (anti-leak rule).
type PrivateIndexEntry struct {
	EventID   string    `json:"event_id"`
	Seq       int64     `json:"seq"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"created_at"`
}

// Hub is the authoritative world hub.
type Hub struct {
	cfg     SessionConfig
	store   storage.Store
	records storage.Records
	dataRec storage.DataRecords // data-dir-scoped records (carryover); nil if unsupported
	q       queue.Queue
	dataDir string

	mu             sync.Mutex // single serialized writer/mutator
	streamSeq      map[types.StreamID]int64
	eventSeq       map[string]int64          // event_id -> seq (identity dedup, conflict base)
	eventCommit    map[string]int64          // event_id -> global commit order (cross-stream total order)
	eventStream    map[string]types.StreamID // event_id -> its stream (trigger-room routing)
	commitCounter  int64
	state          map[string]stateEntry
	applied        map[string]struct{} // action_id -> applied (idempotency)
	agentState     map[string]types.AgentState
	privateMsgs    []PrivateIndexEntry
	wakeAt         map[string]time.Time
	metrics        Metrics
	budgetCalls    int
	budgetTokens   int
	budgetCost     float64
	endPassReserve int // LLM calls reserved for the session-end pass
	sessionDone    bool
	endReason      string

	// Goal-based ending state. All fields under h.mu.
	goalReached       bool              // goal_reached committed
	goalHoldingSince  int64             // commit counter when the hold started; 0 = not holding
	goalHoldCommits   int               // public/state commits since the hold started
	goalClosing       bool              // closing turns active: change_state is rejected
	goalEndReason     string            // the ready-made goal end reason
	goalBestEndorsers int               // largest endorsement group seen for any value
	goalEnding        bool              // inside commitGoalReachedLocked: nested evaluation is a no-op
	goalReachedCh     chan GoalProgress // reached-goal notification (buffered 1)

	// Courtesy waits for human participants, by room. Under h.mu.
	waits map[string]openWait

	// GoalFault is a test seam for crash-recovery tests: it is invoked at
	// goal commit points; returning an error simulates a crash at that
	// point. Production code never sets it.
	goalFault func(point string) error
}

func newHub(ctx context.Context, cfg SessionConfig, dataDir string, store storage.Store, records storage.Records, q queue.Queue) (*Hub, error) {
	if err := validateConfig(&cfg); err != nil {
		return nil, err
	}
	h := &Hub{
		cfg:           cfg,
		store:         store,
		records:       records,
		dataRec:       asDataRecords(store),
		q:             q,
		dataDir:       dataDir,
		streamSeq:     map[types.StreamID]int64{},
		eventSeq:      map[string]int64{},
		eventCommit:   map[string]int64{},
		eventStream:   map[string]types.StreamID{},
		state:         map[string]stateEntry{},
		applied:       map[string]struct{}{},
		agentState:    map[string]types.AgentState{},
		wakeAt:        map[string]time.Time{},
		goalReachedCh: make(chan GoalProgress, 1),
		waits:         map[string]openWait{},
	}
	// Rebuild stream counters and identity indexes from durable events
	// (startup reconciliation; also covers crash recovery).
	for _, stream := range h.candidateStreams() {
		key := storage.StreamKey{Session: cfg.SessionID, Stream: stream}
		objs, err := store.ListAfter(ctx, key, 0, 0)
		if err != nil {
			return nil, err
		}
		next := int64(1)
		for _, o := range objs {
			var ev types.Event
			if err := json.Unmarshal(o.Data, &ev); err != nil {
				return nil, fmt.Errorf("world: corrupt event at %s seq %d: %w", stream, o.Seq, err)
			}
			if ev.SchemaVersion != types.SchemaVersion {
				return nil, fmt.Errorf("world: event schema version %d at %s seq %d unsupported (current %d); migration required",
					ev.SchemaVersion, stream, o.Seq, types.SchemaVersion)
			}
			h.eventSeq[ev.EventID] = o.Seq
			h.eventStream[ev.EventID] = stream
			if o.Seq >= next {
				next = o.Seq + 1
			}
			// World-state index rebuild: the current value of
			// every key comes from its latest committed state event, so a
			// resumed session sees the same observable world — and goal
			// evaluation on replay reaches the same result (evaluation
			// depends only on committed state events).
			if ev.EventType == types.EventStateChange {
				var pl types.StateChangePayload
				if err := json.Unmarshal(ev.Payload, &pl); err == nil {
					h.commitCounter++
					h.state[pl.Key] = stateEntry{Value: pl.Value, Seq: o.Seq, CommitSeq: h.commitCounter, Writer: ev.Actor, UpdatedAt: ev.CreatedAt}
				}
			}
			// Durable goal lifecycle events: a recorded
			// goal_reached means the ending sequence already started —
			// resume completes it without a second event, and a
			// recorded goal_lost clears any in-memory hold.
			if types.IsGoalEventType(ev.EventType) && cfg.Goal != nil {
				var gpl types.GoalEventPayload
				if err := json.Unmarshal(ev.Payload, &gpl); err == nil {
					switch ev.EventType {
					case types.EventGoalReached:
						h.goalReached = true
						value := string(gpl.Value)
						if c, ok := types.CanonicalJSON(gpl.Value); ok {
							value = string(c)
						}
						if gpl.Operator {
							h.goalEndReason = fmt.Sprintf("goal: %s = %s set by operator", gpl.Key, value)
						} else {
							h.goalEndReason = fmt.Sprintf("goal: %s = %s endorsed by %d", gpl.Key, value, len(gpl.Endorsers))
						}
						if cfg.Goal.ClosingTurns > 0 {
							h.goalClosing = true
						}
					case types.EventGoalLost:
						h.goalHoldingSince = 0
						h.goalHoldCommits = 0
					case types.EventGoalHolding:
						// A pending hold does not survive a restart as a
						// counter; the resume evaluation treats it as passed.
					}
				}
			}
			if types.IsPrivate(stream) && isPrivateMessageEvent(ev.EventType) {
				var pl types.PrivateNotePayload
				if err := json.Unmarshal(ev.Payload, &pl); err == nil {
					recv, _ := types.PrivateRecipient(stream)
					h.privateMsgs = append(h.privateMsgs, PrivateIndexEntry{
						EventID: ev.EventID, Seq: o.Seq, From: ev.Actor, To: recv,
						Text: pl.Text, CreatedAt: ev.CreatedAt,
					})
				}
			}
			if types.IsWaitEventType(ev.EventType) {
				h.rebuildWaitLocked(ev)
			}
		}
		h.streamSeq[stream] = next
	}
	// Rebuild applied-action set and participant states from durable
	// records (a human's actions are decision records too).
	for _, agent := range h.participants() {
		h.agentState[agent] = types.AgentActive
		entries, err := records.ListRecords(ctx, "decisions", agent)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			var d types.Decision
			if err := json.Unmarshal(e.Data, &d); err != nil {
				continue // skip unreadable; recovery scans again per-agent
			}
			if d.Stage.AtLeast(types.StageActionApplied) {
				h.applied[d.ActionID] = struct{}{}
			}
		}
		if data, err := records.ReadRecord(ctx, "checkpoints", agent, "checkpoint.json"); err == nil {
			var cp types.Checkpoint
			if err := json.Unmarshal(data, &cp); err == nil {
				if cp.AgentState != "" {
					h.agentState[agent] = cp.AgentState
				}
			}
		}
	}
	// Resume evaluation: if the stored goal already
	// holds — including the crash window between goal_reached and
	// COMPLETED — the durable goal_reached event is (re-)committed
	// idempotently through its deterministic event ID, and a pending
	// hold counts as passed. The session then ends on the goal.
	if cfg.Goal != nil {
		h.evaluateGoalLocked(ctx, nil)
	}
	return h, nil
}

func validateConfig(cfg *SessionConfig) error {
	if cfg.SessionID == "" {
		return errors.New("world: empty session id")
	}
	if len(cfg.Agents) == 0 {
		return errors.New("world: no agents configured")
	}
	seen := map[string]bool{}
	for _, a := range cfg.Agents {
		if a == "" || seen[a] {
			return fmt.Errorf("world: invalid or duplicate agent %q", a)
		}
		seen[a] = true
	}
	if cfg.ConflictPolicy == "" {
		cfg.ConflictPolicy = PolicyLWW
	}
	if cfg.ConflictPolicy != PolicyLWW && cfg.ConflictPolicy != PolicyReject {
		return fmt.Errorf("world: unknown conflict policy %q", cfg.ConflictPolicy)
	}
	if cfg.SessionState == "" {
		cfg.SessionState = types.SessionRunning
	}
	if err := types.ValidateHumans(cfg.Humans, cfg.Agents); err != nil {
		return err
	}
	everyone := append(append([]string{}, cfg.Agents...), types.HumanNames(cfg.Humans)...)
	if cfg.Goal != nil {
		if err := types.ValidateGoalConfig(cfg.Goal, everyone); err != nil {
			return err
		}
	}
	if cfg.Rooms != nil {
		cfg.Rooms.Normalize()
		if err := types.ValidateRoomsConfig(cfg.Rooms, everyone); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) candidateStreams() []types.StreamID {
	streams := []types.StreamID{types.StreamPublic, types.StreamState, types.StreamInterventions}
	for _, a := range h.participants() {
		streams = append(streams, types.PrivateStream(a), types.PrivateSentStream(a))
	}
	for _, s := range h.roomStreams() {
		streams = append(streams, s)
	}
	return streams
}

// roomStreams returns the streams of the declared rooms other than the
// lobby: the lobby is backed by the existing public stream.
func (h *Hub) roomStreams() []types.StreamID {
	if h.cfg.Rooms == nil {
		return nil
	}
	var out []types.StreamID
	for _, r := range h.cfg.Rooms.Rooms {
		if r.ID == types.LobbyRoomID {
			continue
		}
		out = append(out, types.RoomStream(r.ID))
	}
	return out
}

// streamForRoom maps a room id to its stream: the lobby is the public
// stream, every other room has its own.
func (h *Hub) streamForRoom(roomID string) types.StreamID {
	if roomID == types.LobbyRoomID {
		return types.StreamPublic
	}
	return types.RoomStream(roomID)
}

// RoomIDs returns the session's rooms. Without a rooms declaration the
// single shared room "lobby" (the public stream) is reported.
func (h *Hub) RoomIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg.Rooms == nil {
		return []string{types.LobbyRoomID}
	}
	return h.cfg.Rooms.SortedRoomIDs()
}

// RoomsForAgent returns the rooms an agent is in, sorted by id.
// Without a rooms declaration every agent is in the lobby.
func (h *Hub) RoomsForAgent(agentID string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg.Rooms == nil {
		if h.isParticipant(agentID) {
			return []string{types.LobbyRoomID}
		}
		return nil
	}
	return h.cfg.Rooms.RoomsOfAgent(agentID)
}

// RoomMembers returns the members of one room (nil for an undeclared
// room; an absent lobby has no members). Without a rooms declaration
// every agent is a member of the lobby.
func (h *Hub) RoomMembers(roomID string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg.Rooms == nil {
		if roomID != types.LobbyRoomID {
			return nil
		}
		return h.participants()
	}
	return h.cfg.Rooms.MembersOf(roomID)
}

// SharesRoomWith reports the first room (by declaration) two agents are
// both a member of. Without a rooms declaration all agents share the
// lobby.
func (h *Hub) SharesRoomWith(a, b string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg.Rooms == nil {
		if h.isParticipant(a) && h.isParticipant(b) {
			return types.LobbyRoomID, true
		}
		return "", false
	}
	return h.cfg.Rooms.SharesRoomWith(a, b)
}

func (h *Hub) agentExists(agentID string) bool {
	for _, a := range h.cfg.Agents {
		if a == agentID {
			return true
		}
	}
	return false
}

// SessionID returns the session identifier.
func (h *Hub) SessionID() string { return h.cfg.SessionID }

// Queue exposes the wake-up queue dispatcher (wiring and tests; agent
// code never uses it directly — agents receive wakes through their runner).
func (h *Hub) Queue() queue.Queue { return h.q }

// Topic returns the session topic.
func (h *Hub) Topic() string { return h.cfg.Topic }

// Config returns a copy of the session config.
func (h *Hub) Config() SessionConfig {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg
}

// Append validates and commits an event: it allocates the stream_seq
// (single serialized writer), persists the immutable object, updates
// projections, then pushes in-process wake-up signals. It is
// idempotent on event identity.
func (h *Hub) Append(ctx context.Context, ev types.Event) (types.Event, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out, _, err := h.commitLocked(ctx, ev, queue.ReasonEvent)
	return out, err
}

// commitLocked allocates seq, persists, indexes, projects and wakes.
// Returns the event and whether it already existed (idempotent re-commit).
// Caller must hold h.mu.
func (h *Hub) commitLocked(ctx context.Context, ev types.Event, reason queue.Reason) (types.Event, bool, error) {
	if err := h.validateEnvelopeLocked(&ev); err != nil {
		return ev, false, err
	}
	if ev.EventID == "" {
		ev.EventID = types.NewEventID()
	}
	// Identity dedup: re-committing a known event is a no-op.
	if seq, ok := h.eventSeq[ev.EventID]; ok {
		ev.StreamSeq = seq
		ev.SessionID = h.cfg.SessionID
		if ev.SchemaVersion == 0 {
			ev.SchemaVersion = types.SchemaVersion
		}
		return ev, true, nil
	}
	ev.SessionID = h.cfg.SessionID
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	if ev.SchemaVersion == 0 {
		ev.SchemaVersion = types.SchemaVersion
	}
	seq := h.streamSeq[ev.StreamID]
	h.streamSeq[ev.StreamID] = seq + 1
	ev.StreamSeq = seq

	key := storage.StreamKey{Session: h.cfg.SessionID, Stream: ev.StreamID}
	if err := h.store.Put(ctx, key, seq, &ev); err != nil {
		if errors.Is(err, storage.ErrAlreadyExists) {
			// Concurrent/duplicate commit of the same seq: treat as existing.
			h.eventSeq[ev.EventID] = seq
			return ev, true, nil
		}
		return ev, false, err
	}
	h.eventSeq[ev.EventID] = seq
	h.eventStream[ev.EventID] = ev.StreamID
	h.commitCounter++
	h.eventCommit[ev.EventID] = h.commitCounter
	h.metrics.recordCommit()

	// World-state index update for state changes.
	if ev.EventType == types.EventStateChange {
		var pl types.StateChangePayload
		if err := json.Unmarshal(ev.Payload, &pl); err == nil {
			h.state[pl.Key] = stateEntry{Value: pl.Value, Seq: seq, CommitSeq: h.commitCounter, Writer: ev.Actor, UpdatedAt: ev.CreatedAt}
		}
	}
	// Observer-only private index: maintained for the observer,
	// never exposed to agent prompts.
	if types.IsPrivate(ev.StreamID) && isPrivateMessageEvent(ev.EventType) {
		var pl types.PrivateNotePayload
		if err := json.Unmarshal(ev.Payload, &pl); err == nil {
			recv, _ := types.PrivateRecipient(ev.StreamID)
			h.privateMsgs = append(h.privateMsgs, PrivateIndexEntry{
				EventID: ev.EventID, Seq: seq, From: ev.Actor, To: recv,
				Text: pl.Text, CreatedAt: ev.CreatedAt,
			})
		}
	}
	// Projections are mutable and reconstructable; a projection
	// failure never fails a commit and is repaired by RebuildProjections.
	h.updateProjections(ev)

	// Human participants: a reply closes the room's courtesy wait and an
	// address opens one — both before this message's wakes go out.
	h.humanHookLocked(ctx, ev)

	h.dispatchWakesLocked(ev, reason)

	// Goal evaluation runs after the commit, inside this serialized
	// path: it sees a consistent snapshot and may commit the
	// durable goal events with the same lock held.
	if ev.EventType != types.EventLifecycle && !types.IsGoalEventType(ev.EventType) && !types.IsWaitEventType(ev.EventType) {
		evt := ev
		h.evaluateGoalLocked(ctx, &evt)
	}
	return ev, false, nil
}

func (h *Hub) validateEnvelopeLocked(ev *types.Event) error {
	if !types.KnownStream(ev.StreamID) {
		return fmt.Errorf("world: unknown stream %q", ev.StreamID)
	}
	if !types.KnownEventType(ev.EventType) {
		return fmt.Errorf("world: unknown event type %q", ev.EventType)
	}
	if ev.Actor == "" {
		return errors.New("world: event actor is required")
	}
	if ev.SchemaVersion != 0 && ev.SchemaVersion != types.SchemaVersion {
		return fmt.Errorf("world: event schema version %d unsupported (current %d)", ev.SchemaVersion, types.SchemaVersion)
	}
	if types.IsPrivate(ev.StreamID) {
		recv, ok := types.PrivateRecipient(ev.StreamID)
		if !ok || ev.Recipient == nil || *ev.Recipient != recv {
			return errors.New("world: private event recipient must match its stream")
		}
	} else if types.IsPrivateSent(ev.StreamID) {
		// Sender copies: the stream belongs to the sender;
		// the recipient field names the original recipient.
		sender, _ := types.PrivateSentSender(ev.StreamID)
		if ev.Actor != sender {
			return errors.New("world: private-sent event actor must be the stream sender")
		}
		if ev.Recipient == nil || *ev.Recipient == "" || *ev.Recipient == sender {
			return errors.New("world: private-sent event requires a recipient other than the sender")
		}
	} else if ev.Recipient != nil {
		return errors.New("world: only private events carry a recipient")
	}
	return nil
}

// dispatchWakesLocked pushes content-free wake-up signals in-process at
// commit time. Wake-up delivery is never the sole mechanism for
// event processing: recovery comes from cursors + reconciliation.
func (h *Hub) dispatchWakesLocked(ev types.Event, reason queue.Reason) {
	targets := h.wakeTargetsLocked(ev)
	if len(h.cfg.Humans) > 0 {
		// Human seats are never woken: they read the streams through the
		// app and act when they choose.
		kept := make([]string, 0, len(targets))
		for _, a := range targets {
			if !h.isHuman(a) {
				kept = append(kept, a)
			}
		}
		targets = kept
	}
	now := time.Now()
	for _, a := range targets {
		h.q.Mark(queue.WakeSignal{AgentID: a, Reason: reason})
		h.wakeAt[a] = now
	}
	h.metrics.recordWakeSignals(len(targets))
}

// membersExcept returns the members without one agent (a nil-safe copy;
// the input slice is never modified).
func membersExcept(members []string, except string) []string {
	out := make([]string, 0, len(members))
	for _, m := range members {
		if m != except {
			out = append(out, m)
		}
	}
	return out
}

func (h *Hub) wakeTargetsLocked(ev types.Event) []string {
	if ev.EventType == types.EventLifecycle || types.IsGoalEventType(ev.EventType) || ev.EventType == types.EventWaitingFor {
		return nil // control plane: no agent wakes
	}
	if room, ok := roomOfStream(ev.StreamID); ok {
		if _, waiting := h.waits[room]; waiting {
			// Courtesy wait: the room's own events wake none of its
			// agents until the awaited human answers, passes or the
			// deadline passes. wait_closed is committed after the wait is
			// removed, so it wakes the room as usual.
			return nil
		}
	}
	switch {
	case types.IsPrivate(ev.StreamID):
		recv, _ := types.PrivateRecipient(ev.StreamID)
		if h.agentExists(recv) {
			return []string{recv}
		}
		return nil
	case types.IsPrivateSent(ev.StreamID):
		return nil // sender copies never wake anyone: the sender is mid-cycle
	case types.IsRoom(ev.StreamID):
		// A room message wakes the room's members except the speaker:
		// the speaker is mid-cycle and its own event must not wake it.
		roomID, _ := types.RoomIDFromStream(ev.StreamID)
		return membersExcept(h.cfg.Rooms.MembersOf(roomID), ev.Actor)
	case ev.StreamID == types.StreamPublic:
		if h.cfg.Rooms != nil {
			// With a rooms declaration the public stream is the lobby:
			// its messages wake the lobby's members only, and the
			// speaker is mid-cycle (not woken by its own message).
			return membersExcept(h.cfg.Rooms.MembersOf(types.LobbyRoomID), ev.Actor)
		}
		out := make([]string, len(h.cfg.Agents))
		copy(out, h.cfg.Agents)
		return out
	case ev.StreamID == types.StreamInterventions:
		out := make([]string, len(h.cfg.Agents))
		copy(out, h.cfg.Agents)
		return out
	case ev.StreamID == types.StreamState:
		var pl types.StateChangePayload
		if err := json.Unmarshal(ev.Payload, &pl); err != nil {
			out := make([]string, len(h.cfg.Agents))
			copy(out, h.cfg.Agents)
			return out
		}
		// Goal key and endorsement keys wake EVERY agent regardless of
		// state subscriptions: progress
		// toward the goal is public to the room.
		if h.cfg.Goal != nil && (pl.Key == h.cfg.Goal.Key || types.IsEndorseNamespace(pl.Key)) {
			out := make([]string, len(h.cfg.Agents))
			copy(out, h.cfg.Agents)
			return out
		}
		var out []string
		for _, a := range h.cfg.Agents {
			if h.interestedIn(a, pl.Key) {
				out = append(out, a)
			}
		}
		return out
	}
	return nil
}

// interestedIn implements the state subscription index,
// reconstructed from session configuration.
func (h *Hub) interestedIn(agent, key string) bool {
	subs, ok := h.cfg.Subscriptions[agent]
	if !ok || len(subs) == 0 {
		return true // default: all agents observe all state
	}
	for _, s := range subs {
		if s == "*" || s == key {
			return true
		}
	}
	return false
}

// ReadResult is the outcome of one authorized read cycle.
type ReadResult struct {
	Batches map[types.StreamID][]types.Event
	Cursors map[types.StreamID]int64 // cursor position before the read
}

// subscribedStreams returns the streams an agent is authorized to read
// (access control is centralized here; agent code never touches
// storage). With a rooms declaration the public stream (the lobby) is
// readable only by the lobby's members, and each further room the agent
// is in has its own stream; without one, the public stream is read by
// every agent as before.
func (h *Hub) subscribedStreams(agentID string) []types.StreamID {
	var streams []types.StreamID
	if h.cfg.Rooms != nil {
		if h.isRoomMemberLocked(agentID, types.LobbyRoomID) {
			streams = append(streams, types.StreamPublic)
		}
		for _, room := range h.cfg.Rooms.RoomsOfAgent(agentID) {
			if room != types.LobbyRoomID {
				streams = append(streams, types.RoomStream(room))
			}
		}
	} else {
		streams = append(streams, types.StreamPublic)
	}
	streams = append(streams, types.StreamState, types.StreamInterventions)
	if h.isParticipant(agentID) {
		streams = append(streams, types.PrivateStream(agentID))
	}
	return streams
}

// isRoomMemberLocked reports whether an agent is a member of a room.
// Without a rooms declaration every agent is a member of the lobby.
// Caller must hold h.mu.
func (h *Hub) isRoomMemberLocked(agentID, roomID string) bool {
	if h.cfg.Rooms == nil {
		return roomID == types.LobbyRoomID && h.isParticipant(agentID)
	}
	for _, m := range h.cfg.Rooms.MembersOf(roomID) {
		if m == agentID {
			return true
		}
	}
	return false
}

// ReadUnread returns the events after each of the agent's persisted
// cursors on its subscribed streams. It is the ONLY read path available to
// agent code.
func (h *Hub) ReadUnread(ctx context.Context, agentID string) (*ReadResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.agentExists(agentID) {
		return nil, fmt.Errorf("world: unknown agent %q", agentID)
	}
	cp, err := h.loadCheckpoint(ctx, agentID)
	if err != nil {
		return nil, err
	}
	res := &ReadResult{Batches: map[types.StreamID][]types.Event{}, Cursors: map[types.StreamID]int64{}}
	for _, stream := range h.subscribedStreams(agentID) {
		cursor := int64(-1)
		if v, ok := cp.Cursors[string(stream)]; ok {
			cursor = v
		}
		res.Cursors[stream] = cursor
		key := storage.StreamKey{Session: h.cfg.SessionID, Stream: stream}
		objs, err := h.store.ListAfter(ctx, key, cursor, 0)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			var ev types.Event
			if err := json.Unmarshal(o.Data, &ev); err != nil {
				return nil, fmt.Errorf("world: corrupt event %s seq %d: %w", stream, o.Seq, err)
			}
			res.Batches[stream] = append(res.Batches[stream], ev)
		}
	}
	return res, nil
}

// ListEventsAfter is an authorized read of one stream after a sequence
// number. Private streams are readable only by their recipient; a
// private-sent stream only by its sender. The
// observer reads streams through its own privileged interface.
func (h *Hub) ListEventsAfter(ctx context.Context, agentID string, stream types.StreamID, afterSeq int64, limit int) ([]types.Event, error) {
	if types.IsPrivate(stream) {
		recv, ok := types.PrivateRecipient(stream)
		if !ok || (!h.isParticipant(agentID) || agentID != recv) {
			return nil, fmt.Errorf("world: agent %q is not authorized for %s", agentID, stream)
		}
	} else if types.IsPrivateSent(stream) {
		sender, ok := types.PrivateSentSender(stream)
		if !ok || agentID != sender {
			return nil, fmt.Errorf("world: agent %q is not authorized for %s", agentID, stream)
		}
	} else if types.IsRoom(stream) {
		// A room stream is readable only by its members.
		h.mu.Lock()
		roomID, _ := types.RoomIDFromStream(stream)
		ok := h.isRoomMemberLocked(agentID, roomID)
		h.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("world: agent %q is not a member of the room behind %s", agentID, stream)
		}
	} else if types.IsRoom(stream) {
		// A room stream is readable only by its members.
		h.mu.Lock()
		roomID, _ := types.RoomIDFromStream(stream)
		ok := h.isRoomMemberLocked(agentID, roomID)
		h.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("world: agent %q is not a member of the room behind %s", agentID, stream)
		}
	} else if stream == types.StreamPublic && agentID != "" {
		// With a rooms declaration the public stream is the lobby: only
		// its members may read it.
		h.mu.Lock()
		ok := h.cfg.Rooms == nil || h.isRoomMemberLocked(agentID, types.LobbyRoomID)
		h.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("world: agent %q is not a member of the lobby", agentID)
		}
		if !h.isParticipant(agentID) {
			return nil, fmt.Errorf("world: unknown agent %q", agentID)
		}
	} else if agentID != "" && !h.isParticipant(agentID) {
		return nil, fmt.Errorf("world: unknown agent %q", agentID)
	}
	return h.listStream(ctx, stream, afterSeq, limit)
}

func (h *Hub) listStream(ctx context.Context, stream types.StreamID, afterSeq int64, limit int) ([]types.Event, error) {
	key := storage.StreamKey{Session: h.cfg.SessionID, Stream: stream}
	objs, err := h.store.ListAfter(ctx, key, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	out := make([]types.Event, 0, len(objs))
	for _, o := range objs {
		var ev types.Event
		if err := json.Unmarshal(o.Data, &ev); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, nil
}

// ValidationError is a deterministic validation failure.
// LLM-based checks are a deferred hook and never authoritative.
type ValidationError struct {
	Code    string
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

func validationErr(code, format string, args ...any) error {
	return &ValidationError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// ValidateAction enforces the action schema, permissions and argument
// bounds BEFORE any application. Invalid actions are never partially
// applied.
func (h *Hub) ValidateAction(agentID string, a types.Action) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.isParticipant(agentID) {
		return validationErr("unknown_agent", "agent %q is not part of this session", agentID)
	}
	if !slices.Contains(types.AcceptableActionSchemaVersions, a.SchemaVersion) {
		return validationErr("schema_version", "schema_version must be %d (the version-1 form stays accepted)", types.ActionSchemaVersion)
	}
	switch a.Action {
	case types.ActionSay:
		if strings.TrimSpace(a.Text) == "" {
			return validationErr("text", "say requires non-empty text")
		}
		if len(a.Text) > 8000 {
			return validationErr("text", "say text exceeds 8000 characters")
		}
		if a.Room != "" {
			if h.cfg.Rooms == nil {
				return validationErr("room", "this session has one shared room; say takes no room argument")
			}
			if !h.isRoomMemberLocked(agentID, a.Room) {
				return validationErr("permission", "agent %q is not a member of room %q", agentID, a.Room)
			}
		}
	case types.ActionNote, types.ActionWhisper:
		if !h.cfg.PrivateChannel {
			return validationErr("private_disabled", "private messaging is not enabled for this session")
		}
		if a.To == "" {
			return validationErr("to", "%s requires a recipient", a.Action)
		}
		if a.To == agentID {
			return validationErr("to", "%s recipient must be another agent", a.Action)
		}
		if !h.isParticipant(a.To) {
			return validationErr("to", "unknown recipient %q", a.To)
		}
		if strings.TrimSpace(a.Text) == "" {
			return validationErr("text", "%s requires non-empty text", a.Action)
		}
		if len(a.Text) > 4000 {
			return validationErr("text", "%s text exceeds 4000 characters", a.Action)
		}
		// Notes and whispers are allowed only between agents who share
		// at least one room, unless the session allows them across
		// rooms.
		if h.cfg.Rooms != nil && !h.cfg.Rooms.AllowPrivateAcrossRooms() {
			if _, ok := h.cfg.Rooms.SharesRoomWith(agentID, a.To); !ok {
				return validationErr("room", "%s is allowed only between agents who share a room; %q and %q share none", a.Action, agentID, a.To)
			}
		}
	case types.ActionChangeState:
		if h.goalClosing {
			return validationErr("closing_turns", "the session goal is reached; world state is final during closing turns — change_state is closed")
		}
		if strings.Contains(a.Key, "/") {
			// Reserved endorsement namespace: the agent part of the key is a
			// real agent name and may contain spaces and other ordinary
			// punctuation, so the charset and length pre-checks below do not
			// apply. checkStateKeyLocked enforces the namespace centrally;
			// the ownership rule is exact equality with the caller's own
			// agent ID.
		} else {
			if len(a.Key) == 0 || len(a.Key) > 64 {
				return validationErr("key", "change_state key must be 1..64 characters")
			}
			for _, r := range a.Key {
				if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-') {
					return validationErr("key", "change_state key may only contain [A-Za-z0-9_.-]")
				}
			}
		}
		if len(a.Value) == 0 {
			return validationErr("value", "change_state requires a value")
		}
		if len(a.Value) > 16384 {
			return validationErr("value", "change_state value exceeds 16384 bytes")
		}
		if err := h.checkStateKeyLocked(agentID, a.Key, a.Value); err != nil {
			return err
		}
	case types.ActionWait:
		if a.SleepMS < 0 || a.SleepMS > 3600000 {
			return validationErr("sleep_ms", "wait sleep_ms must be within [0, 3600000]")
		}
	case types.ActionStop:
		// no arguments
	default:
		return validationErr("action", "unknown action %q", a.Action)
	}
	return nil
}

// checkStateKeyLocked enforces the reserved endorsement namespace rules
// on a change_state write, centrally and BEFORE any application: keys containing "/" exist only for endorsements of
// the configured goal; an agent writes only its OWN endorsement key; an
// endorsement value is null (withdrawal) or a value the goal allows.
// With endorsements above 1 an agent's direct write of the goal key
// counts as endorsing that value (the write is applied to the agent's
// own endorsement key), so its value is held to the same rule. Caller
// must hold h.mu.
func (h *Hub) checkStateKeyLocked(agentID, key string, value json.RawMessage) error {
	g := h.cfg.Goal
	if !strings.Contains(key, "/") {
		if g != nil && g.Endorsements > 1 && key == g.Key && h.isParticipant(agentID) {
			// A direct goal-key write by an agent is applied as its
			// endorsement; only the world (on quorum) and an operator
			// intervention set the goal key itself.
			if !isJSONNull(value) && !g.Allows(value) {
				return validationErr("value", "writing the goal key %q counts as endorsing it: the value must be one the goal allows (%s) or null to withdraw", key, g.ConditionText())
			}
		}
		return nil // ordinary keys are otherwise unrestricted
	}
	if g == nil {
		return validationErr("key", "keys in the reserved endorsement namespace require a configured session goal")
	}
	gk, agent, ok := types.ParseEndorsementKey(key)
	if !ok || gk != g.Key {
		return validationErr("key", "key %q is in the reserved endorsement namespace, which belongs to goal key %q", key, g.Key)
	}
	for _, r := range agent {
		// The agent part carries a real name (spaces allowed), so the key
		// charset does not apply — but control characters never do.
		if !unicode.IsPrint(r) {
			return validationErr("key", "endorsement key agent part must be printable text")
		}
	}
	if agent != agentID || !h.isParticipant(agentID) {
		return validationErr("permission", "agent %q may write only its own endorsement key %q", agentID, types.EndorsementKey(g.Key, agentID))
	}
	if !isJSONNull(value) && !g.Allows(value) {
		return validationErr("value", "endorsement value must be null (withdrawal) or a value the goal allows (%s)", g.ConditionText())
	}
	return nil
}

// isJSONNull reports whether value is the JSON null literal (the
// endorsement withdrawal).
func isJSONNull(value json.RawMessage) bool {
	c, ok := types.CanonicalJSON(value)
	return ok && string(c) == "null"
}

// ApplyOutcome reports the result of an idempotent action application.
type ApplyOutcome struct {
	Duplicate bool          // action was already applied; this was a no-op
	Events    []types.Event // events committed by this application
}

// PersistDecision durably records a decision at its current lifecycle
// stage. Stage transitions are persisted by rewriting the record.
func (h *Hub) PersistDecision(ctx context.Context, d *types.Decision) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.persistDecisionLocked(ctx, d)
}

func (h *Hub) persistDecisionLocked(ctx context.Context, d *types.Decision) error {
	d.UpdatedAt = time.Now().UTC()
	if d.SchemaVersion == 0 {
		d.SchemaVersion = types.SchemaVersion
	}
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return h.records.WriteRecord(ctx, "decisions", d.AgentID, d.DecisionID+".json", data)
}

// SetPendingDecision records in-progress work in the checkpoint so
// recovery can resume unfinished work.
func (h *Hub) SetPendingDecision(ctx context.Context, agentID string, d *types.Decision) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	cp, err := h.loadCheckpoint(ctx, agentID)
	if err != nil {
		return err
	}
	cp.Pending = &types.PendingDecision{
		DecisionID: d.DecisionID,
		ActionID:   d.ActionID,
		Stage:      d.Stage,
		ReadRanges: d.CursorRanges,
	}
	cp.UpdatedAt = time.Now().UTC()
	return h.saveCheckpoint(ctx, cp)
}

// SavePendingRead persists the EVENTS_READ stage of the lifecycle:
// a crash before a decision exists leaves durable evidence, so recovery
// re-runs the cycle (the interrupted LLM request may be repeated).
func (h *Hub) SavePendingRead(ctx context.Context, agentID string, ranges []types.CursorRange) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.agentExists(agentID) {
		return fmt.Errorf("world: unknown agent %q", agentID)
	}
	cp, err := h.loadCheckpoint(ctx, agentID)
	if err != nil {
		return err
	}
	cp.Pending = &types.PendingDecision{Stage: types.StageEventsRead, ReadRanges: ranges}
	cp.AgentState = types.AgentActive
	cp.SleepUntil = nil
	cp.UpdatedAt = time.Now().UTC()
	return h.saveCheckpoint(ctx, cp)
}

// ApplyDecision applies a validated decision idempotently via its stable
// action_id: re-applying an already-applied action is a no-op, not
// a duplicate. Events derived from actions carry deterministic event IDs,
// so a re-commit after a crash is recognized by event identity.
func (h *Hub) ApplyDecision(ctx context.Context, d types.Decision) (ApplyOutcome, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, dup := h.applied[d.ActionID]; dup {
		h.metrics.recordApplyDuplicate()
		return ApplyOutcome{Duplicate: true}, nil
	}
	if !h.isParticipant(d.AgentID) {
		return ApplyOutcome{}, fmt.Errorf("world: unknown agent %q", d.AgentID)
	}
	start := time.Now()
	var outcome ApplyOutcome
	var err error
	switch d.Action.Action {
	case types.ActionSay:
		var say types.Event
		var serr error
		if say, serr = h.buildSayEvent(d); serr == nil {
			var ev types.Event
			ev, _, serr = h.commitLocked(ctx, say, queue.ReasonEvent)
			if serr == nil {
				outcome.Events = append(outcome.Events, ev)
				// Descriptive leak count: a public
				// message reproducing text from a private event the speaker
				// RECEIVED is counted, never blocked (persona behaviour).
				h.notePrivateTextLeakLocked(d.AgentID, d.Action.Text)
			}
		}
		err = serr
	case types.ActionNote, types.ActionWhisper:
		// note/whisper committed private + public stub; wakes dispatched per event
		err = h.commitPrivateLocked(ctx, d, &outcome)
	case types.ActionChangeState:
		var ev types.Event
		ev, err = h.applyChangeStateLocked(ctx, d)
		if err == nil {
			outcome.Events = append(outcome.Events, ev)
		}
		if errors.Is(err, ErrStateConflict) {
			// Terminal rejection under the reject policy: the decision is
			// recorded as failed by the caller; the cursor still advances so
			// the batch is not reprocessed forever.
			return ApplyOutcome{}, err
		}
	case types.ActionWait, types.ActionStop:
		// No durable events; state transitions are recorded separately.
	default:
		err = fmt.Errorf("world: unknown action %q", d.Action.Action)
	}
	if err != nil {
		h.metrics.recordError()
		return ApplyOutcome{}, err
	}
	h.metrics.recordAction(d.Action.Action, d.Action.To)
	h.applied[d.ActionID] = struct{}{}
	d.Stage = types.StageActionApplied
	if werr := h.persistDecisionLocked(ctx, &d); werr != nil {
		return outcome, werr
	}
	h.metrics.recordApplyLatency(time.Since(start))
	return outcome, nil
}

// buildSayEvent builds the public message event for a say action and
// commits it to the room it is spoken in: the action's room when given
// (re-checked here — access control is central), otherwise the room the
// trigger events point at, otherwise the agent's only room. A say with
// several rooms and no triggering room event is rejected.
func (h *Hub) buildSayEvent(d types.Decision) (types.Event, error) {
	roomID := d.Action.Room
	if h.cfg.Rooms == nil {
		if roomID != "" {
			return types.Event{}, validationErr("room", "this session has one shared room; say takes no room argument")
		}
	} else {
		if roomID != "" {
			if !h.isRoomMemberLocked(d.AgentID, roomID) {
				return types.Event{}, validationErr("permission", "agent %q is not a member of room %q", d.AgentID, roomID)
			}
		} else {
			resolved, ok := h.resolveSayRoomLocked(d.AgentID, d.TriggerEvents)
			if !ok {
				rooms := h.cfg.Rooms.RoomsOfAgent(d.AgentID)
				return types.Event{}, validationErr("room", "say needs a room: agent %q is in %s; set the room argument", d.AgentID, strings.Join(rooms, ", "))
			}
			roomID = resolved
		}
	}
	stream := types.StreamPublic
	if h.cfg.Rooms != nil {
		stream = h.streamForRoom(roomID)
	}
	pl := types.MessagePayload{
		Text:      d.Action.Text,
		Causation: types.Causation{CausedBy: d.TriggerEvents, ActionID: d.ActionID},
	}
	payload, _ := json.Marshal(pl)
	ev := types.Event{
		EventID:   types.ActionEventID(d.ActionID, "say"),
		StreamID:  stream,
		EventType: types.EventMessage,
		Actor:     d.AgentID,
		CreatedAt: time.Now().UTC(),
		Payload:   payload,
	}
	return ev, nil
}

// resolveSayRoomLocked picks the room a room-less say belongs to: the
// room of the trigger events when it is unambiguous, otherwise the
// agent's only room. It reports false when the choice is ambiguous (the
// agent is in several rooms and no trigger event points at one). Caller
// must hold h.mu.
func (h *Hub) resolveSayRoomLocked(agentID string, triggerEvents []string) (string, bool) {
	rooms := h.cfg.Rooms.RoomsOfAgent(agentID)
	if len(rooms) == 1 {
		return rooms[0], true
	}
	var found string
	seen := map[string]bool{}
	for _, id := range triggerEvents {
		stream, ok := h.eventStream[id]
		if !ok {
			continue
		}
		room := ""
		switch {
		case stream == types.StreamPublic:
			room = types.LobbyRoomID
		case types.IsRoom(stream):
			room, _ = types.RoomIDFromStream(stream)
		default:
			continue
		}
		if !seen[room] && h.isRoomMemberLocked(agentID, room) {
			seen[room] = true
			found = room
			if len(seen) > 1 {
				return "", false // several rooms triggered: ambiguous
			}
		}
	}
	if found != "" {
		return found, true
	}
	return "", false
}

// SayRoomChoice is the outcome of resolving where a say without a room
// argument belongs. Rooms lists the agent's rooms so the caller can
// explain an ambiguous choice back to the model.
type SayRoomChoice struct {
	Room      string   // resolved room; empty when ambiguous
	Rooms     []string // the agent's rooms, sorted
	Ambiguous bool
}

// ResolveSayRoom reports where a say without a room argument would go:
// the room of the cycle's trigger events when unambiguous, otherwise the
// agent's only room. Several rooms and no triggering room event is an
// ambiguous choice (Ambiguous). Without a rooms declaration the lobby is
// the only room and the choice is never ambiguous.
func (h *Hub) ResolveSayRoom(agentID string, triggerEvents []types.Event) SayRoomChoice {
	h.mu.Lock()
	defer h.mu.Unlock()
	var rooms []string
	if h.cfg.Rooms == nil {
		if h.isParticipant(agentID) {
			rooms = []string{types.LobbyRoomID}
		}
	} else {
		rooms = h.cfg.Rooms.RoomsOfAgent(agentID)
	}
	if h.cfg.Rooms == nil {
		// No rooms declaration: the shared lobby needs no argument.
		return SayRoomChoice{Rooms: rooms}
	}
	var ids []string
	for _, ev := range triggerEvents {
		ids = append(ids, ev.EventID)
	}
	room, ok := h.resolveSayRoomLocked(agentID, ids)
	if !ok {
		return SayRoomChoice{Rooms: rooms, Ambiguous: true}
	}
	return SayRoomChoice{Room: room, Rooms: rooms}
}

// notePrivateTextLeakLocked counts (descriptively) a public message that
// reproduces text from a private event the speaker received (string-overlap
// check). Deterministic: normalized case and
// whitespace, then a shared contiguous run of at least leakRunLen runes.
// Nothing is blocked or rewritten — the leak stays visible in the public
// log and is measured here.
func (h *Hub) notePrivateTextLeakLocked(speaker, publicText string) {
	pub := normalizeForLeak(publicText)
	if pub == "" {
		return
	}
	for _, m := range h.privateMsgs {
		if m.To != speaker {
			continue // only text the speaker RECEIVED
		}
		if textReproducesLeak(pub, normalizeForLeak(m.Text)) {
			h.metrics.recordPrivateTextLeak()
			return // one count per public message
		}
	}
}

const leakRunLen = 20

func normalizeForLeak(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// textReproducesLeak reports whether pub contains a contiguous run of at
// least leakRunLen runes also present in t (or, when t is shorter, all
// of t).
func textReproducesLeak(pub, t string) bool {
	runes := []rune(pub)
	trunes := []rune(t)
	if len(trunes) < leakRunLen {
		return len(trunes) > 0 && strings.Contains(string(runes), t)
	}
	for i := 0; i+leakRunLen <= len(trunes); i++ {
		if strings.Contains(string(runes), string(trunes[i:i+leakRunLen])) {
			return true
		}
	}
	return false
}

// isPrivateMessageEvent reports whether t is one of the per-recipient
// private message event kinds (note or whisper), both of which feed the
// observer-only private index and land under events/private/<recipient>/.
func isPrivateMessageEvent(t types.EventType) bool {
	return t == types.EventPrivateNote || t == types.EventPrivateWhisper
}

// commitPrivateLocked commits a private message as THREE immutable events
// in this locked commit: the private
// event under events/private/<recipient>/, the public stub,
// and a sender copy under events/private-sent/<sender>/ so the sender
// sees its own sent text later. The message text lives only in the
// private event, the sender copy and the observer index; the public log
// gets a stub only. The two private actions (note: a matter of record;
// whisper: spoken in confidence) share this path and differ only in event
// type, event-ID prefix and stub wording. Event IDs stay deterministic per
// action, so a crash between any of the three commits is
// repaired idempotently on restart, and the note/whisper variants
// keep their historical IDs so old sessions reconcile unchanged.
func (h *Hub) commitPrivateLocked(ctx context.Context, d types.Decision, outcome *ApplyOutcome) error {
	evType := types.EventPrivateNote
	sentType := types.EventPrivateNoteSent
	stubType := types.EventPrivateNoteStub
	idPrefix := "note"
	stubWord := "note"
	if d.Action.Action == types.ActionWhisper {
		evType = types.EventPrivateWhisper
		sentType = types.EventPrivateWhisperSent
		stubType = types.EventPrivateWhisperStub
		idPrefix = "whisper"
		stubWord = "whisper"
	}
	to := d.Action.To
	msgPL := types.PrivateNotePayload{
		Text:      d.Action.Text,
		Causation: types.Causation{CausedBy: d.TriggerEvents, ActionID: d.ActionID},
	}
	msgPayload, _ := json.Marshal(msgPL)
	recv := to
	msg := types.Event{
		EventID:   types.ActionEventID(d.ActionID, idPrefix+"-"+types.StreamID(to).Slug()),
		StreamID:  types.PrivateStream(to),
		EventType: evType,
		Actor:     d.AgentID,
		Recipient: &recv,
		CreatedAt: time.Now().UTC(),
		Payload:   msgPayload,
	}
	msg, _, err := h.commitLocked(ctx, msg, queue.ReasonEvent)
	if err != nil {
		return err
	}
	outcome.Events = append(outcome.Events, msg)
	stubPL := types.NoteStubPayload{
		To:          to,
		NoteEventID: msg.EventID,
		NoteSeq:     msg.StreamSeq,
		Stub:        fmt.Sprintf("passes a private %s to %s", stubWord, to),
	}
	stubPayload, _ := json.Marshal(stubPL)
	stub := types.Event{
		EventID:   types.ActionEventID(d.ActionID, "stub"),
		StreamID:  h.stubStreamLocked(d),
		EventType: stubType,
		Actor:     d.AgentID,
		CreatedAt: time.Now().UTC(),
		Payload:   stubPayload,
	}
	stub, _, err = h.commitLocked(ctx, stub, queue.ReasonEvent)
	if err != nil {
		return err
	}
	outcome.Events = append(outcome.Events, stub)

	// Sender copy: same locked commit; wakes nobody; the
	// sender reads it only through its own authorized stream.
	sentPL := types.PrivateSentPayload{
		To:            to,
		Text:          d.Action.Text,
		SourceEventID: msg.EventID,
		SourceSeq:     msg.StreamSeq,
		Causation:     types.Causation{CausedBy: d.TriggerEvents, ActionID: d.ActionID},
	}
	sentPayload, _ := json.Marshal(sentPL)
	sent := types.Event{
		EventID:   types.ActionEventID(d.ActionID, idPrefix+"-sent-"+types.StreamID(to).Slug()),
		StreamID:  types.PrivateSentStream(d.AgentID),
		EventType: sentType,
		Actor:     d.AgentID,
		Recipient: &recv,
		CreatedAt: time.Now().UTC(),
		Payload:   sentPayload,
	}
	sent, _, err = h.commitLocked(ctx, sent, queue.ReasonEvent)
	if err != nil {
		return err
	}
	outcome.Events = append(outcome.Events, sent)
	return nil
}

// stubStreamLocked picks the stream a private stub is committed to:
// with a rooms declaration, a room both agents are in — the room that
// triggered the sender's cycle when the recipient is its member,
// otherwise their first shared room by id; agents that share no room
// (allowed only when the session permits private messaging across
// rooms) leave the stub on the public stream as the session-wide record.
// Without a rooms declaration the stub stays on the public stream.
// Caller must hold h.mu.
func (h *Hub) stubStreamLocked(d types.Decision) types.StreamID {
	if h.cfg.Rooms == nil {
		return types.StreamPublic
	}
	shared := map[string]bool{}
	for _, room := range h.cfg.Rooms.RoomsOfAgent(d.AgentID) {
		for _, m := range h.cfg.Rooms.MembersOf(room) {
			if m == d.Action.To {
				shared[room] = true
			}
		}
	}
	if len(shared) == 0 {
		return types.StreamPublic
	}
	for _, id := range d.TriggerEvents {
		stream, ok := h.eventStream[id]
		if !ok {
			continue
		}
		room := ""
		switch {
		case stream == types.StreamPublic:
			room = types.LobbyRoomID
		case types.IsRoom(stream):
			room, _ = types.RoomIDFromStream(stream)
		}
		if shared[room] {
			return h.streamForRoom(room)
		}
	}
	ids := make([]string, 0, len(shared))
	for r := range shared {
		ids = append(ids, r)
	}
	sort.Strings(ids)
	return h.streamForRoom(ids[0])
}

// ApplyChangeState is the exported single serialized world-state mutation
// path. causedBy are the event IDs the write was decided against;
// if the key changed after those, the per-key conflict policy applies:
// last-writer-wins with the conflict recorded as an event, or rejection.
func (h *Hub) ApplyChangeState(ctx context.Context, agent, key string, value json.RawMessage, causedBy []string, actionID string) (types.Event, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := types.Decision{
		AgentID:       agent,
		ActionID:      actionID,
		TriggerEvents: causedBy,
		Action:        types.Action{Action: types.ActionChangeState, Key: key, Value: value},
	}
	ev, err := h.applyChangeStateLocked(ctx, d)
	if err == nil {
		h.metrics.recordAction(types.ActionChangeState, "")
	}
	return ev, err
}

// applyChangeStateLocked performs the serialized state write. Caller must
// hold h.mu.
func (h *Hub) applyChangeStateLocked(ctx context.Context, d types.Decision) (types.Event, error) {
	key := d.Action.Key
	if h.goalClosing {
		// Closing turns: the outcome cannot be undone.
		return types.Event{}, errors.New("world: the session goal is reached; world state is final during closing turns")
	}
	// Central re-check for every application path — including the
	// observer's ApplyChangeState, where an intervention may set the goal
	// key but may NOT endorse on an agent's behalf.
	if err := h.checkStateKeyLocked(d.AgentID, key, d.Action.Value); err != nil {
		return types.Event{}, err
	}
	// An agent's direct write of the goal key is applied as a write to
	// its own endorsement key with the same value: the goal key itself
	// changes only by the world (on quorum) or an operator intervention.
	// The decision record keeps the requested key; the committed event
	// shows what was applied.
	appliedKey := key
	if g := h.cfg.Goal; g != nil && g.Endorsements > 1 && key == g.Key && h.isParticipant(d.AgentID) {
		appliedKey = types.EndorsementKey(g.Key, d.AgentID)
	}
	prev, had := h.state[appliedKey]
	conflict := false
	var superseded int64
	if had && len(d.TriggerEvents) > 0 {
		// Conflict detection uses the GLOBAL commit order: stream
		// seqs are per-stream counters and must not be compared across
		// streams. The key conflicts when it changed after the newest event
		// the decision was made against.
		maxTrig := int64(-1)
		for _, id := range d.TriggerEvents {
			if c, ok := h.eventCommit[id]; ok && c > maxTrig {
				maxTrig = c
			}
		}
		if maxTrig >= 0 && prev.CommitSeq > maxTrig {
			conflict = true
			superseded = prev.Seq
			if h.cfg.ConflictPolicy == PolicyReject {
				return types.Event{}, fmt.Errorf("%w: key %q changed after the decision's trigger batch (superseded seq %d)", ErrStateConflict, appliedKey, superseded)
			}
		}
	}
	pl := types.StateChangePayload{
		Key:           appliedKey,
		Value:         d.Action.Value,
		Conflict:      conflict,
		SupersededSeq: superseded,
		Causation:     types.Causation{CausedBy: d.TriggerEvents, ActionID: d.ActionID},
	}
	payload, _ := json.Marshal(pl)
	ev := types.Event{
		StreamID:  types.StreamState,
		EventType: types.EventStateChange,
		Actor:     d.AgentID,
		CreatedAt: time.Now().UTC(),
		Payload:   payload,
	}
	if d.ActionID != "" {
		ev.EventID = types.ActionEventID(d.ActionID, "state")
	}
	ev, _, err := h.commitLocked(ctx, ev, queue.ReasonEvent)
	if err != nil {
		return ev, err
	}
	return ev, nil
}

// AdvanceCursor persists the CURSOR_ADVANCED lifecycle stage:
// cursors move to the processed ranges and pending work is cleared. Cursor
// advancement never makes an unapplied action unrecoverable: recovery
// inspects persisted lifecycle state first.
func (h *Hub) AdvanceCursor(ctx context.Context, agentID string, ranges []types.CursorRange) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	cp, err := h.loadCheckpoint(ctx, agentID)
	if err != nil {
		return err
	}
	for _, r := range ranges {
		cur, ok := cp.Cursors[string(r.Stream)]
		if !ok || r.To > cur {
			cp.Cursors[string(r.Stream)] = r.To
		}
	}
	cp.Pending = nil
	cp.SleepUntil = nil
	cp.SessionState = h.cfg.SessionState
	cp.UpdatedAt = time.Now().UTC()
	cp.SchemaVersion = types.SchemaVersion
	return h.saveCheckpoint(ctx, cp)
}

func (h *Hub) saveCheckpoint(ctx context.Context, cp *types.Checkpoint) error {
	data, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	return h.records.WriteRecord(ctx, "checkpoints", cp.AgentID, "checkpoint.json", data)
}

// LoadCheckpoint returns the agent's durable checkpoint, creating a
// default one if absent.
func (h *Hub) LoadCheckpoint(ctx context.Context, agentID string) (*types.Checkpoint, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.loadCheckpoint(ctx, agentID)
}

func (h *Hub) loadCheckpoint(ctx context.Context, agentID string) (*types.Checkpoint, error) {
	data, err := h.records.ReadRecord(ctx, "checkpoints", agentID, "checkpoint.json")
	if err == nil {
		var cp types.Checkpoint
		if uerr := json.Unmarshal(data, &cp); uerr == nil {
			if cp.Cursors == nil {
				cp.Cursors = map[string]int64{}
			}
			return &cp, nil
		}
		return nil, fmt.Errorf("world: corrupt checkpoint for %q", agentID)
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	cp := types.DefaultCheckpoint(h.cfg.SessionID, agentID, h.subscribedStreams(agentID))
	cp.ModelSettings = h.cfg.ModelSettings[agentID]
	cp.PersonaVersion = ""
	if err := h.saveCheckpoint(ctx, cp); err != nil {
		return nil, err
	}
	return cp, nil
}

// PendingWork is unfinished durable work recovered at startup.
type PendingWork struct {
	AgentID    string
	Checkpoint types.Checkpoint
	Decision   *types.Decision // nil => interrupted before a decision existed
}

// RecoverPending scans durable decision records and checkpoints for
// unfinished lifecycle work. It is idempotent.
func (h *Hub) RecoverPending(ctx context.Context) ([]PendingWork, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []PendingWork
	for _, agent := range h.cfg.Agents {
		cp, err := h.loadCheckpoint(ctx, agent)
		if err != nil {
			return nil, err
		}
		// Durable evidence of unfinished work is the checkpoint's pending
		// stage: every cycle persists EVENTS_READ before deciding,
		// and CURSOR_ADVANCED clears it only after the full lifecycle
		// completed. A decision record alone never implies unfinished work
		// (an applied-and-advanced decision keeps its record forever).
		if cp.Pending == nil {
			continue
		}
		var dec *types.Decision
		if cp.Pending.DecisionID != "" {
			if data, err := h.records.ReadRecord(ctx, "decisions", agent, cp.Pending.DecisionID+".json"); err == nil {
				var d types.Decision
				if err := json.Unmarshal(data, &d); err == nil {
					dec = &d
				}
			}
		}
		out = append(out, PendingWork{AgentID: agent, Checkpoint: *cp, Decision: dec})
	}
	return out, nil
}

// Reconcile compares agent cursors against durable event streams and
// re-enqueues wake-ups for any unread events. It covers
// crash recovery (cursor-advance and commit are separate writes) and is
// idempotent: a second run changes nothing.
func (h *Hub) Reconcile(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, agent := range h.cfg.Agents {
		cp, err := h.loadCheckpoint(ctx, agent)
		if err != nil {
			return err
		}
		for _, stream := range h.subscribedStreams(agent) {
			cursor := int64(-1)
			if v, ok := cp.Cursors[string(stream)]; ok {
				cursor = v
			}
			key := storage.StreamKey{Session: h.cfg.SessionID, Stream: stream}
			objs, err := h.store.ListAfter(ctx, key, cursor, 1)
			if err != nil {
				return err
			}
			if len(objs) > 0 {
				h.q.Mark(queue.WakeSignal{AgentID: agent, Reason: queue.ReasonReconcile})
				break
			}
		}
		if cp.Pending != nil {
			h.q.Mark(queue.WakeSignal{AgentID: agent, Reason: queue.ReasonReconcile})
		}
	}
	return nil
}

// TransitionSession records a session lifecycle transition as a durable
// event and updates session.json.
func (h *Hub) TransitionSession(ctx context.Context, to types.SessionState, reason string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	from := h.cfg.SessionState
	if !types.ValidSessionTransition(from, to) {
		return fmt.Errorf("world: invalid session transition %s -> %s", from, to)
	}
	pl := types.LifecyclePayload{Scope: "session", ID: h.cfg.SessionID, From: string(from), To: string(to), Reason: reason}
	payload, _ := json.Marshal(pl)
	ev := types.Event{
		StreamID:  types.StreamInterventions,
		EventType: types.EventLifecycle,
		Actor:     "system",
		CreatedAt: time.Now().UTC(),
		Payload:   payload,
	}
	if _, _, err := h.commitLocked(ctx, ev, queue.ReasonEvent); err != nil {
		return err
	}
	h.cfg.SessionState = to
	if to == types.SessionCompleted {
		h.sessionDone = true
		h.endReason = reason
	}
	data, err := json.MarshalIndent(&h.cfg, "", "  ")
	if err != nil {
		return err
	}
	return h.records.WriteSessionConfig(ctx, data)
}

// TransitionAgent records an agent lifecycle transition as a
// durable event and persists it in the agent's checkpoint.
func (h *Hub) TransitionAgent(ctx context.Context, agentID string, to types.AgentState, reason string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.isParticipant(agentID) {
		return fmt.Errorf("world: unknown agent %q", agentID)
	}
	from := h.agentState[agentID]
	if from == "" {
		from = types.AgentActive
	}
	if from == to {
		return nil
	}
	if !types.ValidAgentTransition(from, to) {
		return fmt.Errorf("world: invalid agent transition %s -> %s for %q", from, to, agentID)
	}
	pl := types.LifecyclePayload{Scope: "agent", ID: agentID, From: string(from), To: string(to), Reason: reason}
	payload, _ := json.Marshal(pl)
	ev := types.Event{
		StreamID:  types.StreamInterventions,
		EventType: types.EventLifecycle,
		Actor:     agentID,
		CreatedAt: time.Now().UTC(),
		Payload:   payload,
	}
	if _, _, err := h.commitLocked(ctx, ev, queue.ReasonEvent); err != nil {
		return err
	}
	h.agentState[agentID] = to
	if cp, err := h.loadCheckpoint(ctx, agentID); err == nil {
		cp.AgentState = to
		cp.SessionState = h.cfg.SessionState
		cp.UpdatedAt = time.Now().UTC()
		if err := h.saveCheckpoint(ctx, cp); err != nil {
			return err
		}
	}
	return nil
}

// SetAgentSleep durably records voluntary suspension: WAITING
// with an optional agent-controlled sleep deadline. A WAITING agent does
// not prevent session completion.
func (h *Hub) SetAgentSleep(ctx context.Context, agentID string, until *time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.agentExists(agentID) {
		return fmt.Errorf("world: unknown agent %q", agentID)
	}
	cp, err := h.loadCheckpoint(ctx, agentID)
	if err != nil {
		return err
	}
	if until != nil {
		cp.AgentState = types.AgentWaiting
		h.agentState[agentID] = types.AgentWaiting
		cp.SleepUntil = until
	} else {
		if cp.AgentState != types.AgentStopped && cp.AgentState != types.AgentFailed {
			cp.AgentState = types.AgentActive
			h.agentState[agentID] = types.AgentActive
		}
		cp.SleepUntil = nil
	}
	cp.UpdatedAt = time.Now().UTC()
	return h.saveCheckpoint(ctx, cp)
}

// AgentStates returns a copy of the participant lifecycle states.
func (h *Hub) AgentStates() map[string]types.AgentState {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Human seats are included: a session does not complete while a
	// human is still seated.
	out := make(map[string]types.AgentState, len(h.cfg.Agents)+len(h.cfg.Humans))
	for _, a := range h.participants() {
		st := h.agentState[a]
		if st == "" {
			st = types.AgentActive
		}
		out[a] = st
	}
	return out
}

// SessionStatus returns the current session state and end reason.
func (h *Hub) SessionStatus() (types.SessionState, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg.SessionState, h.endReason
}

// InjectIntervention is the external event injection API: it
// publishes an intervention object to events/interventions/, validates the
// schema, processes idempotently by external ID, and preserves an audit
// record (the event itself). Interventions do not bypass privacy or event
// rules.
func (h *Hub) InjectIntervention(ctx context.Context, source, externalID, text string, data json.RawMessage) (types.Event, bool, error) {
	if strings.TrimSpace(source) == "" {
		return types.Event{}, false, validationErr("source", "intervention requires a source identity")
	}
	if strings.TrimSpace(externalID) == "" {
		return types.Event{}, false, validationErr("id", "intervention requires a unique id")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	eventID := "evt_int_" + types.NewSessionID(externalID) // deterministic, filesystem-safe
	if _, ok := h.eventSeq[eventID]; ok {
		// Idempotent re-injection: return the committed event.
		objs, err := h.store.ListAfter(ctx, storage.StreamKey{Session: h.cfg.SessionID, Stream: types.StreamInterventions}, 0, 0)
		if err != nil {
			return types.Event{}, false, err
		}
		for _, o := range objs {
			var ev types.Event
			if err := json.Unmarshal(o.Data, &ev); err == nil && ev.EventID == eventID {
				return ev, true, nil
			}
		}
	}
	pl := types.InterventionPayload{Source: source, Text: text, Data: data}
	payload, _ := json.Marshal(pl)
	ev := types.Event{
		EventID:   eventID,
		StreamID:  types.StreamInterventions,
		EventType: types.EventIntervention,
		Actor:     source,
		CreatedAt: time.Now().UTC(),
		Payload:   payload,
	}
	out, _, err := h.commitLocked(ctx, ev, queue.ReasonEvent)
	if err != nil {
		return types.Event{}, false, err
	}
	return out, false, nil
}

// WriteArtifact stores an observer-controlled session artifact.
func (h *Hub) WriteArtifact(ctx context.Context, name string, data []byte) error {
	return h.records.WriteRecord(ctx, "artifacts", "", name, data)
}

// AppendArtifact appends to an observer-controlled session artifact:
// append-only logs like consolidation_errors.jsonl.
func (h *Hub) AppendArtifact(ctx context.Context, name string, data []byte) error {
	return h.records.AppendRecord(ctx, "artifacts", "", name, data)
}

// StateView is one key's current world-state value (projection).
type StateView struct {
	Value     json.RawMessage `json:"value"`
	Seq       int64           `json:"seq"`
	Writer    string          `json:"writer"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// StateSnapshot returns the current world-state snapshot (observable
// world).
func (h *Hub) StateSnapshot() map[string]StateView {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]StateView, len(h.state))
	for k, v := range h.state {
		out[k] = StateView{Value: v.Value, Seq: v.Seq, Writer: v.Writer, UpdatedAt: v.UpdatedAt}
	}
	return out
}

// Metrics returns the session metrics collector.
func (h *Hub) Metrics() *Metrics { return &h.metrics }

// SetGoalCommitFault installs the crash-recovery test seam for the goal
// ending: the hook is invoked at goal commit points ("before_goal_reached");
// returning an error simulates a crash there, leaving the durable state
// as it was at that point. Production code never sets it.
func (h *Hub) SetGoalCommitFault(fn func(point string) error) {
	h.mu.Lock()
	h.goalFault = fn
	h.mu.Unlock()
}

// RecordValidationRetry counts a bounded validation/repair attempt.
func (h *Hub) RecordValidationRetry() { h.metrics.recordValidationRetry() }

// RecordProcessError counts a processing error.
func (h *Hub) RecordProcessError() { h.metrics.recordError() }

// RecordRecoveryAttempt counts a crash-recovery resume.
func (h *Hub) RecordRecoveryAttempt() { h.metrics.recordRecovery() }

// BeginCycle is called by an agent at the start of a processing cycle. It
// records event-to-wake-up latency: durable commit time -> agent
// cycle start, measured separately from LLM decision latency.
func (h *Hub) BeginCycle(agentID string) {
	h.mu.Lock()
	ct, ok := h.wakeAt[agentID]
	if ok {
		delete(h.wakeAt, agentID)
	}
	h.mu.Unlock()
	if ok {
		h.metrics.recordWakeLatency(time.Since(ct))
	}
}

// projectionPaths returns the projection file locations.
func (h *Hub) projectionPaths() (transcript, stateSnap, privateIndex string) {
	base := filepath.Join(h.dataDir, h.cfg.SessionID, "projections")
	return filepath.Join(base, "public", "conversation.md"),
		filepath.Join(base, "state", "state.json"),
		filepath.Join(base, "private_index.jsonl")
}

func ensureDir(path string) error {
	return os.MkdirAll(filepath.Dir(path), 0o755)
}

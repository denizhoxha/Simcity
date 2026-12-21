package world

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"corridor/queue"
	"corridor/types"
)

// Human participants. A human seat is a participant like an agent for
// every world rule — rooms, private messaging, endorsements and the goal
// majority — but it makes no model calls: its actions arrive through the
// session inbox (SubmitHumanAction) and it is never woken. When an agent
// names the human in a room, the room holds a short courtesy wait: the
// room's own events wake none of its agents until the human answers,
// passes, leaves or the deadline passes. Agents woken by anything else
// act normally, and a message they post in the waiting room is accepted.

// openWait is one room's open courtesy wait.
type openWait struct {
	eventID string // the waiting_for event
	payload types.WaitPayload
}

// participants lists every participant: agents, then humans.
func (h *Hub) participants() []string {
	out := make([]string, 0, len(h.cfg.Agents)+len(h.cfg.Humans))
	out = append(out, h.cfg.Agents...)
	return append(out, types.HumanNames(h.cfg.Humans)...)
}

// isParticipant reports whether name is an agent or a human seat.
func (h *Hub) isParticipant(name string) bool {
	return h.agentExists(name) || h.isHuman(name)
}

// isHuman reports whether name is a human seat.
func (h *Hub) isHuman(name string) bool {
	for _, s := range h.cfg.Humans {
		if s.Name == name {
			return true
		}
	}
	return false
}

// humanSeat returns the seat of a human participant.
func (h *Hub) humanSeat(name string) (types.HumanSeat, bool) {
	for _, s := range h.cfg.Humans {
		if s.Name == name {
			return s, true
		}
	}
	return types.HumanSeat{}, false
}

// Humans returns the session's human seats.
func (h *Hub) Humans() []types.HumanSeat {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]types.HumanSeat(nil), h.cfg.Humans...)
}

// IsHuman reports whether a participant is a human seat.
func (h *Hub) IsHuman(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.isHuman(name)
}

// HumanDisclosed reports whether agents are told that a participant is a
// person: true for a disclosed human seat, false for agents and for a
// camouflaged seat.
func (h *Hub) HumanDisclosed(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	seat, ok := h.humanSeat(name)
	return ok && !seat.Camouflaged()
}

// Participants lists agents and human seats.
func (h *Hub) Participants() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.participants()
}

// SessionDir is the session's folder on disk.
func (h *Hub) SessionDir() string {
	return filepath.Join(h.dataDir, h.cfg.SessionID)
}

// roomOfStream maps a conversation stream to its room id. Without a rooms
// declaration the public stream is the shared room.
func roomOfStream(stream types.StreamID) (string, bool) {
	if stream == types.StreamPublic {
		return types.LobbyRoomID, true
	}
	if types.IsRoom(stream) {
		return types.RoomIDFromStream(stream)
	}
	return "", false
}

// roomMembersLocked returns a room's members, humans included. Caller
// must hold h.mu.
func (h *Hub) roomMembersLocked(roomID string) []string {
	if h.cfg.Rooms == nil {
		if roomID != types.LobbyRoomID {
			return nil
		}
		return h.participants()
	}
	return h.cfg.Rooms.MembersOf(roomID)
}

// humanHookLocked runs at commit time, before the wakes of a room message
// are dispatched: a human's message closes the wait open for them in that
// room (answered), so the reply wakes the room as usual; an agent's
// message naming a human member opens a wait, so the room's agents are
// not woken by it. Caller must hold h.mu.
func (h *Hub) humanHookLocked(ctx context.Context, ev types.Event) {
	if len(h.cfg.Humans) == 0 || ev.EventType != types.EventMessage {
		return
	}
	room, ok := roomOfStream(ev.StreamID)
	if !ok {
		return
	}
	if h.isHuman(ev.Actor) {
		if w, open := h.waits[room]; open && w.payload.Human == ev.Actor {
			h.closeWaitLocked(ctx, room, types.WaitAnswered, time.Now().UTC())
		}
		return
	}
	if _, open := h.waits[room]; open {
		return // one wait per room; another address does not extend it
	}
	var pl types.MessagePayload
	if err := json.Unmarshal(ev.Payload, &pl); err != nil {
		return
	}
	for _, seat := range h.cfg.Humans {
		if h.agentState[seat.Name] == types.AgentStopped {
			continue // a human who left is not waited for
		}
		if !contains(h.roomMembersLocked(room), seat.Name) {
			continue
		}
		if !types.NamesParticipant(pl.Text, seat.Name) {
			continue
		}
		h.metrics.recordHumanAddressed(ev.Actor)
		now := time.Now().UTC()
		wp := types.WaitPayload{
			Human:      seat.Name,
			Room:       room,
			AskedBy:    ev.Actor,
			AskEventID: ev.EventID,
			OpenedAt:   now,
			Deadline:   now.Add(seat.Wait()),
		}
		payload, _ := json.Marshal(wp)
		wev := types.Event{
			EventID:   "wait-" + ev.EventID,
			StreamID:  ev.StreamID,
			EventType: types.EventWaitingFor,
			Actor:     "system",
			CreatedAt: now,
			Payload:   payload,
		}
		committed, _, err := h.commitLocked(ctx, wev, queue.ReasonEvent)
		if err != nil {
			h.metrics.recordError()
			return
		}
		h.waits[room] = openWait{eventID: committed.EventID, payload: wp}
		h.metrics.recordWaitOpened()
		return // one wait per message
	}
}

// closeWaitLocked closes a room's open wait with a reason and commits
// wait_closed, which wakes the room's agents. Caller must hold h.mu.
func (h *Hub) closeWaitLocked(ctx context.Context, room, reason string, now time.Time) {
	w, ok := h.waits[room]
	if !ok {
		return
	}
	delete(h.waits, room)
	wp := w.payload
	wp.Reason = reason
	payload, _ := json.Marshal(wp)
	ev := types.Event{
		EventID:   "closed-" + w.eventID,
		StreamID:  h.streamForRoomAny(room),
		EventType: types.EventWaitClosed,
		Actor:     "system",
		CreatedAt: now,
		Payload:   payload,
	}
	if _, _, err := h.commitLocked(ctx, ev, queue.ReasonEvent); err != nil {
		h.metrics.recordError()
		return
	}
	h.metrics.recordWaitClosed(reason, now.Sub(wp.OpenedAt))
}

// streamForRoomAny maps a room to its stream with or without a rooms
// declaration.
func (h *Hub) streamForRoomAny(room string) types.StreamID {
	if h.cfg.Rooms == nil {
		return types.StreamPublic
	}
	return h.streamForRoom(room)
}

// CloseExpiredWaits closes every courtesy wait whose deadline has passed
// (timed out). The runner calls it on a short ticker.
func (h *Hub) CloseExpiredWaits(ctx context.Context, now time.Time) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	var expired []string
	for room, w := range h.waits {
		if !now.Before(w.payload.Deadline) {
			expired = append(expired, room)
		}
	}
	sort.Strings(expired)
	for _, room := range expired {
		h.closeWaitLocked(ctx, room, types.WaitTimedOut, now.UTC())
	}
	return len(expired)
}

// OpenWait is a courtesy wait as agents and the observer see it.
type OpenWait struct {
	Room     string
	Human    string
	AskedBy  string
	Deadline time.Time
}

// OpenWaits lists the open courtesy waits, sorted by room.
func (h *Hub) OpenWaits() []OpenWait {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]OpenWait, 0, len(h.waits))
	for room, w := range h.waits {
		out = append(out, OpenWait{Room: room, Human: w.payload.Human, AskedBy: w.payload.AskedBy, Deadline: w.payload.Deadline})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Room < out[j].Room })
	return out
}

// HumanSubmitResult is the outcome of one inbox action.
type HumanSubmitResult struct {
	Duplicate bool
	Events    []types.Event
}

// SubmitHumanAction validates and applies one action of a human seat
// through the same path as agent decisions, idempotent by the action's
// id. A say closes the wait open for the human in its room (answered, at
// commit time); a wait action is a pass: it closes the human's open wait
// in its room, or every open wait for the human when no room is given;
// stop leaves the session and closes the human's waits. Human actions use
// no model call and count against no call, token or cost limit.
func (h *Hub) SubmitHumanAction(ctx context.Context, human string, ha types.HumanAction) (HumanSubmitResult, error) {
	if !h.IsHuman(human) {
		return HumanSubmitResult{}, validationErr("unknown_human", "%q is not a human seat of this session", human)
	}
	if st, _ := h.SessionStatus(); st == types.SessionCompleted {
		return HumanSubmitResult{}, validationErr("session_completed", "the session has ended")
	}
	actionID := "human-" + strings.ReplaceAll(human, " ", "_") + "-" + ha.ID
	h.mu.Lock()
	_, dup := h.applied[actionID]
	left := h.agentState[human] == types.AgentStopped
	h.mu.Unlock()
	if dup {
		h.metrics.recordApplyDuplicate()
		return HumanSubmitResult{Duplicate: true}, nil
	}
	if left {
		return HumanSubmitResult{}, validationErr("left", "you have left the session")
	}
	a := ha.Action
	if err := h.ValidateAction(human, a); err != nil {
		return HumanSubmitResult{}, err
	}
	if a.Action == types.ActionWait && a.Room != "" {
		h.mu.Lock()
		member := h.isRoomMemberLocked(human, a.Room)
		h.mu.Unlock()
		if !member {
			return HumanSubmitResult{}, validationErr("room", "%q is not a member of room %q", human, a.Room)
		}
	}
	d := types.Decision{
		DecisionID:    "human-" + ha.ID,
		ActionID:      actionID,
		AgentID:       human,
		SessionID:     h.SessionID(),
		SchemaVersion: types.SchemaVersion,
		Action:        a,
		Stage:         types.StageDecisionPersisted,
		CreatedAt:     time.Now().UTC(),
		Validation:    &types.ValidationResult{OK: true, Attempts: 1},
	}
	out, err := h.ApplyDecision(ctx, d)
	if err != nil {
		return HumanSubmitResult{}, err
	}
	if out.Duplicate {
		return HumanSubmitResult{Duplicate: true}, nil
	}
	h.metrics.recordHumanAction(a.Action)
	switch a.Action {
	case types.ActionWait:
		h.mu.Lock()
		for _, room := range h.waitRoomsOfLocked(human) {
			if a.Room == "" || a.Room == room {
				h.closeWaitLocked(ctx, room, types.WaitPassed, time.Now().UTC())
			}
		}
		h.mu.Unlock()
	case types.ActionStop:
		h.mu.Lock()
		for _, room := range h.waitRoomsOfLocked(human) {
			h.closeWaitLocked(ctx, room, types.WaitLeft, time.Now().UTC())
		}
		h.mu.Unlock()
		if err := h.TransitionAgent(ctx, human, types.AgentStopped, "left the session"); err != nil {
			return HumanSubmitResult{Events: out.Events}, err
		}
	}
	return HumanSubmitResult{Events: out.Events}, nil
}

// waitRoomsOfLocked lists the rooms with an open wait for a human, sorted.
// Caller must hold h.mu.
func (h *Hub) waitRoomsOfLocked(human string) []string {
	var out []string
	for room, w := range h.waits {
		if w.payload.Human == human {
			out = append(out, room)
		}
	}
	sort.Strings(out)
	return out
}

// rebuildWaitLocked restores open waits from durable events on startup.
func (h *Hub) rebuildWaitLocked(ev types.Event) {
	var wp types.WaitPayload
	if err := json.Unmarshal(ev.Payload, &wp); err != nil {
		return
	}
	switch ev.EventType {
	case types.EventWaitingFor:
		h.waits[wp.Room] = openWait{eventID: ev.EventID, payload: wp}
	case types.EventWaitClosed:
		delete(h.waits, wp.Room)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

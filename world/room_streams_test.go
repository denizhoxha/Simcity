package world_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

const roomRoomsJSON = `{
  "max_members_per_room": 12,
  "max_rooms_per_agent": 3,
  "private_across_rooms": false,
  "rooms": [
    { "id": "lobby", "members": [] },
    { "id": "cabinet", "members": ["Ada", "Bo"] },
    { "id": "security", "members": ["Cy", "Ada"] }
  ]
}`

func roomHub(t *testing.T, agents ...string) (*world.Hub, string) {
	t.Helper()
	cfg, err := types.ParseRoomsConfig([]byte(roomRoomsJSON))
	if err != nil {
		t.Fatal(err)
	}
	hub, dir, err := bootstrapRooms(t, cfg, agents...)
	if err != nil {
		t.Fatal(err)
	}
	return hub, dir
}

func roomHubPrivate(t *testing.T) *world.Hub {
	t.Helper()
	cfg, err := types.ParseRoomsConfig([]byte(roomRoomsJSON))
	if err != nil {
		t.Fatal(err)
	}
	hub, _, err := bootstrapRoomsPrivate(t, cfg, "Ada", "Bo", "Cy")
	if err != nil {
		t.Fatal(err)
	}
	return hub
}

func nowUTC() time.Time { return time.Now().UTC() }

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func sayDecision(hub *world.Hub, agent, text, room string, triggers []string) types.Decision {
	return types.Decision{
		DecisionID:    types.NewDecisionID(),
		ActionID:      types.NewActionID(),
		SessionID:     hub.SessionID(),
		AgentID:       agent,
		Action:        types.Action{SchemaVersion: types.ActionSchemaVersion, Action: types.ActionSay, Text: text, Room: room},
		TriggerEvents: triggers,
		Stage:         types.StageDecisionPersisted,
	}
}

func TestRoomSayLandsOnRoomStream(t *testing.T) {
	ctx := context.Background()
	hub, dir := roomHub(t, "Ada", "Bo", "Cy")
	d := sayDecision(hub, "Ada", "the cabinet meets", "cabinet", nil)
	out, err := hub.ApplyDecision(ctx, d)
	if err != nil {
		t.Fatalf("apply say: %v", err)
	}
	if len(out.Events) != 1 || out.Events[0].StreamID != types.RoomStream("cabinet") {
		t.Fatalf("say went to %v, want the cabinet stream", out.Events)
	}
	// On disk: events/rooms/cabinet/.
	if _, err := os.Stat(filepath.Join(dir, hub.SessionID(), "events", "rooms", "cabinet")); err != nil {
		t.Fatalf("room event directory missing: %v", err)
	}
	// The lobby transcript did NOT get the room message.
	lobby, err := os.ReadFile(filepath.Join(dir, hub.SessionID(), "projections", "public", "conversation.md"))
	if err == nil && strings.Contains(string(lobby), "the cabinet meets") {
		t.Fatal("room message leaked into the lobby transcript")
	}
	roomTr, err := os.ReadFile(filepath.Join(dir, hub.SessionID(), "projections", "rooms", "cabinet", "conversation.md"))
	if err != nil || !strings.Contains(string(roomTr), "the cabinet meets") {
		t.Fatalf("room transcript missing the message: %v / %q", err, roomTr)
	}
}

func TestRoomStreamReadAccess(t *testing.T) {
	ctx := context.Background()
	hub, _ := roomHub(t, "Ada", "Bo", "Cy")
	if _, err := hub.ApplyDecision(ctx, sayDecision(hub, "Ada", "hi", "cabinet", nil)); err != nil {
		t.Fatal(err)
	}
	stream := types.RoomStream("cabinet")
	if _, err := hub.ListEventsAfter(ctx, "Bo", stream, 0, 0); err != nil {
		t.Fatalf("member read refused: %v", err)
	}
	if _, err := hub.ListEventsAfter(ctx, "Cy", stream, 0, 0); err == nil {
		t.Fatal("non-member read of the cabinet stream accepted")
	}
	// The lobby has no members: its stream is closed to everyone here.
	if _, err := hub.ListEventsAfter(ctx, "Ada", types.StreamPublic, 0, 0); err == nil {
		t.Fatal("read of the member-less lobby accepted")
	}
}

func TestRoomWakeTargets(t *testing.T) {
	hub, _ := roomHub(t, "Ada", "Bo", "Cy")
	q := hub.Queue()
	if _, err := hub.ApplyDecision(context.Background(), sayDecision(hub, "Ada", "hi", "cabinet", nil)); err != nil {
		t.Fatal(err)
	}
	// A cabinet message wakes the cabinet's members EXCEPT the speaker
	// (the speaker is mid-cycle and its own event must not wake it) and
	// nobody else.
	if q.Depth("Bo") == 0 {
		t.Fatalf("cabinet member not woken: Bo=%d", q.Depth("Bo"))
	}
	if q.Depth("Ada") != 0 {
		t.Fatalf("speaker Ada woken by her own cabinet message: %d", q.Depth("Ada"))
	}
	if q.Depth("Cy") != 0 {
		t.Fatal("non-member Cy woken by a cabinet message")
	}
}

func TestLobbyWakeTargetsFollowDeclaration(t *testing.T) {
	// lobby members: Bo and Cy; Ada is only in cabinet.
	cfg, err := types.ParseRoomsConfig([]byte(`{
	  "rooms": [
	    { "id": "lobby", "members": ["Bo", "Cy"] },
	    { "id": "cabinet", "members": ["Ada"] }
	  ]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	hub, _, err := bootstrapRooms(t, cfg, "Ada", "Bo", "Cy")
	if err != nil {
		t.Fatal(err)
	}
	q := hub.Queue()
	// Bo says into the lobby (the public stream).
	d := types.Decision{
		DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
		SessionID: hub.SessionID(), AgentID: "Bo",
		Action: types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "hello all"},
		Stage:  types.StageDecisionPersisted,
	}
	if _, err := hub.ApplyDecision(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	// Bo's lobby message wakes the lobby's members except the speaker;
	// Ada is not a lobby member at all.
	if q.Depth("Cy") == 0 {
		t.Fatalf("lobby member not woken: Cy=%d", q.Depth("Cy"))
	}
	if q.Depth("Bo") != 0 {
		t.Fatalf("speaker Bo woken by his own lobby message: %d", q.Depth("Bo"))
	}
	if q.Depth("Ada") != 0 {
		t.Fatal("Ada woken by a lobby message although she is not a lobby member")
	}
}

func TestSayRoomResolution(t *testing.T) {
	ctx := context.Background()
	hub, _ := roomHub(t, "Ada", "Bo", "Cy")

	// Ada is in cabinet and security: a room-less say triggered by a
	// cabinet event goes to the cabinet.
	cabMsg := types.Event{StreamID: types.RoomStream("cabinet"), EventType: types.EventMessage, Actor: "Bo",
		CreatedAt: nowUTC(), Payload: mustJSON(t, types.MessagePayload{Text: "x"})}
	cab, err := hub.Append(ctx, cabMsg)
	if err != nil {
		t.Fatal(err)
	}
	choice := hub.ResolveSayRoom("Ada", []types.Event{cab})
	if choice.Room != "cabinet" || choice.Ambiguous {
		t.Fatalf("ResolveSayRoom = %+v", choice)
	}

	// No trigger and two rooms: ambiguous, with the rooms listed.
	choice = hub.ResolveSayRoom("Ada", nil)
	if !choice.Ambiguous || len(choice.Rooms) != 2 {
		t.Fatalf("expected ambiguity, got %+v", choice)
	}

	// Cy is in one room only: a room-less say resolves without a trigger.
	choice = hub.ResolveSayRoom("Cy", nil)
	if choice.Room != "security" || choice.Ambiguous {
		t.Fatalf("single-room resolution = %+v", choice)
	}

	// Without a rooms declaration the lobby needs no argument and the
	// room argument is rejected.
	plain, _ := bootstrap(t, "Ada", "Bo")
	choice = plain.ResolveSayRoom("Ada", nil)
	if choice.Room != "" || choice.Ambiguous {
		t.Fatalf("no-declaration resolution = %+v", choice)
	}
	if err := plain.ValidateAction("Ada", types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "x", Room: "cabinet"}); err == nil {
		t.Fatal("room argument accepted in a session without rooms")
	}
}

func TestSayRoomPermission(t *testing.T) {
	hub, _ := roomHub(t, "Ada", "Bo", "Cy")
	// Cy is not in the cabinet.
	err := hub.ValidateAction("Cy", types.Action{SchemaVersion: 2, Action: types.ActionSay, Text: "x", Room: "cabinet"})
	if err == nil || !strings.Contains(err.Error(), "not a member") {
		t.Fatalf("want membership rejection, got %v", err)
	}
	// Ada is: accepted.
	if err := hub.ValidateAction("Ada", types.Action{SchemaVersion: 2, Action: types.ActionSay, Text: "x", Room: "cabinet"}); err != nil {
		t.Fatalf("member say rejected: %v", err)
	}
	// The old schema version stays valid.
	if err := hub.ValidateAction("Ada", types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "x"}); err != nil {
		t.Fatalf("old action form rejected: %v", err)
	}
	if err := hub.ValidateAction("Ada", types.Action{SchemaVersion: 7, Action: types.ActionSay, Text: "x"}); err == nil {
		t.Fatal("unknown schema version accepted")
	}
}

func TestPrivateRoomSharing(t *testing.T) {
	hub := roomHubPrivate(t)
	// Bo and Cy share no room: the note is rejected centrally.
	err := hub.ValidateAction("Bo", types.Action{SchemaVersion: 2, Action: types.ActionNote, To: "Cy", Text: "x"})
	if err == nil || !strings.Contains(err.Error(), "share") {
		t.Fatalf("want room-sharing rejection, got %v", err)
	}
	// Ada and Bo share the cabinet: allowed.
	if err := hub.ValidateAction("Ada", types.Action{SchemaVersion: 2, Action: types.ActionNote, To: "Bo", Text: "x"}); err != nil {
		t.Fatalf("shared-room note rejected: %v", err)
	}
}

func TestPrivateAcrossRoomsSwitch(t *testing.T) {
	cfg, err := types.ParseRoomsConfig([]byte(`{
	  "private_across_rooms": true,
	  "rooms": [
	    { "id": "lobby", "members": [] },
	    { "id": "cabinet", "members": ["Ada", "Bo"] },
	    { "id": "security", "members": ["Cy"] }
	  ]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	hub, _, err := bootstrapRoomsPrivate(t, cfg, "Ada", "Bo", "Cy")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.ValidateAction("Bo", types.Action{SchemaVersion: 2, Action: types.ActionNote, To: "Cy", Text: "x"}); err != nil {
		t.Fatalf("note across rooms rejected despite the switch: %v", err)
	}
	// The stub of a cross-room note stays on the public stream (the
	// session-wide record).
	d := types.Decision{
		DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
		SessionID: hub.SessionID(), AgentID: "Bo",
		Action: types.Action{SchemaVersion: 2, Action: types.ActionNote, To: "Cy", Text: "across the rooms"},
		Stage:  types.StageDecisionPersisted,
	}
	out, err := hub.ApplyDecision(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range out.Events {
		if ev.EventType == types.EventPrivateNoteStub && ev.StreamID != types.StreamPublic {
			t.Fatalf("cross-room stub went to %s, want the public stream", ev.StreamID)
		}
	}
}

func TestPrivateStubRoomRouting(t *testing.T) {
	ctx := context.Background()
	hub := roomHubPrivate(t)
	// Ada notes Bo. The cabinet (their shared room) triggered the cycle:
	// the stub lands there, not on the public stream.
	cab, err := hub.Append(ctx, types.Event{StreamID: types.RoomStream("cabinet"), EventType: types.EventMessage, Actor: "Bo",
		CreatedAt: nowUTC(), Payload: mustJSON(t, types.MessagePayload{Text: "x"})})
	if err != nil {
		t.Fatal(err)
	}
	d := types.Decision{
		DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
		SessionID: hub.SessionID(), AgentID: "Ada",
		Action:        types.Action{SchemaVersion: 2, Action: types.ActionNote, To: "Bo", Text: "memo"},
		TriggerEvents: []string{cab.EventID},
		Stage:         types.StageDecisionPersisted,
	}
	out, err := hub.ApplyDecision(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	var stub types.Event
	for _, ev := range out.Events {
		if ev.EventType == types.EventPrivateNoteStub {
			stub = ev
		}
	}
	if stub.StreamID != types.RoomStream("cabinet") {
		t.Fatalf("stub stream = %s, want the cabinet", stub.StreamID)
	}
}

func TestRoomStreamsResume(t *testing.T) {
	ctx := context.Background()
	hub, dir := roomHub(t, "Ada", "Bo", "Cy")
	if _, err := hub.ApplyDecision(ctx, sayDecision(hub, "Ada", "first", "cabinet", nil)); err != nil {
		t.Fatal(err)
	}
	// Resume: the room stream's sequence continues, nothing is lost.
	q := queue.New()
	hub2, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, SessionID: hub.SessionID(), Agents: []string{"Ada", "Bo", "Cy"},
	}, q)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	d := sayDecision(hub2, "Ada", "second", "cabinet", nil)
	out, err := hub2.ApplyDecision(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	if out.Events[0].StreamSeq != 2 {
		t.Fatalf("resumed room seq = %d, want 2 (the first event was 1)", out.Events[0].StreamSeq)
	}
	evs, err := hub2.Observer().AllEvents(ctx, types.RoomStream("cabinet"), 0, 0)
	if err != nil || len(evs) != 2 {
		t.Fatalf("room stream after resume: %d events, %v", len(evs), err)
	}
	// The room transcript is rebuilt from durable events.
	if err := hub2.RebuildProjections(ctx); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, hub.SessionID(), "projections", "rooms", "cabinet", "conversation.md"))
	if err != nil || !strings.Contains(string(data), "second") || !strings.Contains(string(data), "first") {
		t.Fatalf("rebuilt room transcript wrong: %v / %q", err, data)
	}
}

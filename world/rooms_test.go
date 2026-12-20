package world_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

// bootstrapRooms creates a session with a rooms declaration; the error
// is returned, not fatal, so rejection tests can assert on it.
func bootstrapRooms(t *testing.T, rooms *types.RoomsConfig, agents ...string) (*world.Hub, string, error) {
	t.Helper()
	return bootstrapRoomsPrivate(t, rooms, agents...)
}

// bootstrapRoomsPrivate is bootstrapRooms with the private channel on.
func bootstrapRoomsPrivate(t *testing.T, rooms *types.RoomsConfig, agents ...string) (*world.Hub, string, error) {
	t.Helper()
	dir := t.TempDir()
	q := queue.New()
	opts := world.BootstrapOptions{
		DataDir:        dir,
		Topic:          "test topic",
		Agents:         agents,
		ConflictPolicy: world.PolicyLWW,
		PromptVersion:  "test-v1",
		PrivateChannel: true,
		Rooms:          rooms,
	}
	hub, created, err := world.BootstrapSession(context.Background(), opts, q)
	if err != nil {
		return nil, "", err
	}
	if !created {
		t.Fatal("expected a created session")
	}
	return hub, dir, nil
}

const roomsJSON = `{
  "max_members_per_room": 12,
  "max_rooms_per_agent": 3,
  "private_across_rooms": false,
  "rooms": [
    { "id": "lobby", "members": [] },
    { "id": "cabinet", "members": ["Ada", "Bo"] },
    { "id": "security", "members": ["Cy", "Ada"] }
  ]
}`

func roomsConfig(t *testing.T) *types.RoomsConfig {
	t.Helper()
	cfg, err := types.ParseRoomsConfig([]byte(roomsJSON))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestRoomsStoredInSessionConfig(t *testing.T) {
	hub, dir, err := bootstrapRooms(t, roomsConfig(t), "Ada", "Bo", "Cy")
	if err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}
	data, rerr := os.ReadFile(filepath.Join(dir, sessionIDOf(t, dir), "session.json"))
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !strings.Contains(string(data), `"rooms"`) {
		t.Fatalf("session.json has no rooms field:\n%s", data)
	}
	// The stored declaration must round-trip exactly.
	var cfg world.SessionConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Rooms == nil || len(cfg.Rooms.Rooms) != 3 {
		t.Fatalf("stored rooms did not round-trip: %+v", cfg.Rooms)
	}
	_ = hub
}

func TestRoomsNoDeclarationWritesNoField(t *testing.T) {
	_, dir := bootstrap(t, "Ada", "Bo")
	data, err := os.ReadFile(filepath.Join(dir, sessionIDOf(t, dir), "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"rooms"`) {
		t.Fatalf("a session without a rooms file must write no rooms field:\n%s", data)
	}
}

func TestResumeStoredRoomsWin(t *testing.T) {
	_, dir, err := bootstrapRooms(t, roomsConfig(t), "Ada", "Bo", "Cy")
	if err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}
	// Resume with a DIFFERENT declaration: the stored one must win.
	other, err := types.ParseRoomsConfig([]byte(`{"rooms":[{"id":"lobby","members":["Ada","Bo","Cy"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	q := queue.New()
	opts := world.BootstrapOptions{DataDir: dir, SessionID: sessionIDOf(t, dir), Rooms: other}
	hub, created, err := world.BootstrapSession(context.Background(), opts, q)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if created {
		t.Fatal("expected a resumed session")
	}
	if got := hub.RoomMembers("security"); len(got) != 2 {
		t.Fatalf("stored rooms did not win: security members = %v", got)
	}
}

func TestRoomsRejectedAtCreation(t *testing.T) {
	cases := []struct {
		name   string
		rooms  string
		agents []string
		want   string
	}{
		{"agent in no room", `{"rooms":[{"id":"cabinet","members":["Ada"]}]}`, []string{"Ada", "Bo"}, "Bo\" is in no room"},
		{"unknown member", `{"rooms":[{"id":"cabinet","members":["Ada","Zoe"]}]}`, []string{"Ada", "Bo"}, "unknown agent \"Zoe\""},
		{"member cap", `{"max_members_per_room":1,"rooms":[{"id":"cabinet","members":["Ada","Bo"]}]}`, []string{"Ada", "Bo"}, "over the cap of 1"},
		{"room cap", `{"max_rooms_per_agent":1,"rooms":[{"id":"a","members":["Ada","Bo"]},{"id":"b","members":["Ada","Bo"]}]}`, []string{"Ada", "Bo"}, "over the cap of 1"},
	}
	for _, tc := range cases {
		cfg, perr := types.ParseRoomsConfig([]byte(tc.rooms))
		if perr != nil {
			t.Fatalf("%s: parse: %v", tc.name, perr)
		}
		_, _, err := bootstrapRooms(t, cfg, tc.agents...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestHubRoomQueries(t *testing.T) {
	hub, _, err := bootstrapRooms(t, roomsConfig(t), "Ada", "Bo", "Cy")
	if err != nil {
		t.Fatal(err)
	}
	if got := hub.RoomIDs(); len(got) != 3 || got[0] != "cabinet" || got[2] != "security" {
		t.Errorf("RoomIDs = %v", got)
	}
	if got := hub.RoomsForAgent("Ada"); len(got) != 2 || got[0] != "cabinet" || got[1] != "security" {
		t.Errorf("RoomsForAgent(Ada) = %v", got)
	}
	if got := hub.RoomMembers("lobby"); len(got) != 0 {
		t.Errorf("lobby members = %v, want none", got)
	}
	if room, ok := hub.SharesRoomWith("Ada", "Cy"); !ok || room != "security" {
		t.Errorf("SharesRoomWith(Ada,Cy) = %q,%v", room, ok)
	}
	if _, ok := hub.SharesRoomWith("Bo", "Cy"); ok {
		t.Errorf("Bo and Cy share no room")
	}
}

func TestHubRoomQueriesWithoutDeclaration(t *testing.T) {
	hub, _ := bootstrap(t, "Ada", "Bo")
	if got := hub.RoomIDs(); len(got) != 1 || got[0] != types.LobbyRoomID {
		t.Errorf("RoomIDs = %v", got)
	}
	if got := hub.RoomsForAgent("Ada"); len(got) != 1 || got[0] != types.LobbyRoomID {
		t.Errorf("RoomsForAgent = %v", got)
	}
	if got := hub.RoomMembers(types.LobbyRoomID); len(got) != 2 {
		t.Errorf("lobby members = %v, want all agents", got)
	}
	if room, ok := hub.SharesRoomWith("Ada", "Bo"); !ok || room != types.LobbyRoomID {
		t.Errorf("SharesRoomWith = %q,%v", room, ok)
	}
}

func TestRoomStreamIDsAndSlugs(t *testing.T) {
	s := types.RoomStream("cabinet")
	if !types.IsRoom(s) || !types.KnownStream(s) {
		t.Fatalf("room stream not known: %q", s)
	}
	if s.Slug() != "rooms/cabinet" {
		t.Errorf("slug = %q", s.Slug())
	}
	if id, ok := types.RoomIDFromStream(s); !ok || id != "cabinet" {
		t.Errorf("RoomIDFromStream = %q,%v", id, ok)
	}
	if types.StreamPublic.Slug() != "public" {
		t.Errorf("public slug changed: %q", types.StreamPublic.Slug())
	}
}

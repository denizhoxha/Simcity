package types_test

import (
	"strings"
	"testing"

	"corridor/types"
)

const validRoomsFile = `{
  "max_members_per_room": 12,
  "max_rooms_per_agent": 3,
  "private_across_rooms": false,
  "rooms": [
    { "id": "lobby", "members": [] },
    { "id": "cabinet", "members": ["Christian Stocker", "Andreas Babler", "Beate Meinl-Reisinger"] },
    { "id": "security", "members": ["Gerhard Karner", "Klaudia Tanner", "Christian Stocker"] }
  ]
}`

func parse(t *testing.T, s string) *types.RoomsConfig {
	t.Helper()
	cfg, err := types.ParseRoomsConfig([]byte(s))
	if err != nil {
		t.Fatalf("ParseRoomsConfig: %v", err)
	}
	return cfg
}

func TestParseRoomsValid(t *testing.T) {
	cfg := parse(t, validRoomsFile)
	if cfg.MaxMembersPerRoom != 12 || cfg.MaxRoomsPerAgent != 3 || cfg.PrivateAcrossRooms {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if len(cfg.Rooms) != 3 {
		t.Fatalf("want 3 rooms, got %d", len(cfg.Rooms))
	}
}

func TestParseRoomsErrors(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"no rooms", `{"rooms":[]}`, "declares no rooms"},
		{"upper-case id", `{"rooms":[{"id":"Lobby","members":[]}]}`, "[a-z0-9_-]{1,32}"},
		{"id too long", `{"rooms":[{"id":"` + strings.Repeat("a", 33) + `","members":[]}]}`, "[a-z0-9_-]{1,32}"},
		{"duplicate room id", `{"rooms":[{"id":"a","members":[]},{"id":"a","members":[]}]}`, "duplicate room id"},
		{"duplicate member", `{"rooms":[{"id":"a","members":["X","X"]}]}`, "lists member \"X\" twice"},
		{"not json", `{`, "parse rooms file"},
	}
	for _, c := range cases {
		_, err := types.ParseRoomsConfig([]byte(c.in))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want error containing %q, got %v", c.name, c.want, err)
		}
	}
}

func TestValidateRooms(t *testing.T) {
	agents := []string{"Christian Stocker", "Andreas Babler", "Beate Meinl-Reisinger", "Gerhard Karner", "Klaude Tanner"}
	cfg := parse(t, validRoomsFile)
	cfg.Rooms[2].Members = []string{"Gerhard Karner", "Klaude Tanner", "Christian Stocker"} // fix the typo consistently
	if err := types.ValidateRoomsConfig(cfg, agents); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*types.RoomsConfig)
		want string
	}{
		{"unknown agent", func(c *types.RoomsConfig) { c.Rooms[1].Members = append(c.Rooms[1].Members, "Nobody") }, "unknown agent \"Nobody\""},
		{"member cap", func(c *types.RoomsConfig) {
			c.MaxMembersPerRoom = 2
			c.Rooms[1].Members = []string{"Christian Stocker", "Andreas Babler", "Beate Meinl-Reisinger"}
		}, "over the cap of 2"},
		{"room cap", func(c *types.RoomsConfig) {
			c.MaxRoomsPerAgent = 1
			// Christian Stocker is in cabinet and security.
		}, "is in 2 rooms, over the cap of 1"},
		{"agent in no room", func(c *types.RoomsConfig) {
			c.Rooms = c.Rooms[:2] // security gone; Karner and Tanner have no room
		}, "is in no room"},
	}
	for _, tc := range cases {
		bad := parse(t, validRoomsFile)
		bad.Rooms[2].Members = []string{"Gerhard Karner", "Klaude Tanner", "Christian Stocker"}
		tc.mut(bad)
		err := types.ValidateRoomsConfig(bad, agents)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestRoomsNormalizeDefaults(t *testing.T) {
	cfg := parse(t, `{"rooms":[{"id":"lobby","members":["A"]}]}`)
	if cfg.MaxMembersPerRoom != 0 {
		t.Fatalf("caps should be unset before Normalize, got %+v", cfg)
	}
	cfg.Normalize()
	if cfg.MaxMembersPerRoom != types.DefaultMaxMembersPerRoom || cfg.MaxRoomsPerAgent != types.DefaultMaxRoomsPerAgent {
		t.Fatalf("Normalize did not fill defaults: %+v", cfg)
	}
}

func TestRoomsQueries(t *testing.T) {
	cfg := parse(t, validRoomsFile)
	if got := cfg.RoomsOfAgent("Christian Stocker"); len(got) != 2 || got[0] != "cabinet" || got[1] != "security" {
		t.Errorf("RoomsOfAgent = %v", got)
	}
	if got := cfg.MembersOf("cabinet"); len(got) != 3 {
		t.Errorf("MembersOf = %v", got)
	}
	if got := cfg.MembersOf("nowhere"); got != nil {
		t.Errorf("MembersOf(undeclared) = %v, want nil", got)
	}
	if room, ok := cfg.SharesRoomWith("Christian Stocker", "Andreas Babler"); !ok || room != "cabinet" {
		t.Errorf("SharesRoomWith = %q,%v", room, ok)
	}
	if _, ok := cfg.SharesRoomWith("Gerhard Karner", "Andreas Babler"); ok {
		t.Errorf("Karner and Babler share no room")
	}
	if ids := cfg.SortedRoomIDs(); len(ids) != 3 || ids[0] != "cabinet" {
		t.Errorf("SortedRoomIDs = %v", ids)
	}
}

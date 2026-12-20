package agents_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"corridor/llm"
	"corridor/types"
)

func roomRooms(t *testing.T) *types.RoomsConfig {
	t.Helper()
	cfg, err := types.ParseRoomsConfig([]byte(`{
	  "rooms": [
	    { "id": "lobby", "members": [] },
	    { "id": "cabinet", "members": ["Ada", "Bo"] },
	    { "id": "security", "members": ["Cy", "Ada"] }
	  ]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func sayRoomAction(t *testing.T, text, room string) string {
	t.Helper()
	b, err := json.Marshal(types.Action{SchemaVersion: types.ActionSchemaVersion, Action: types.ActionSay, Text: text, Room: room})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A room session end to end: a room-less say from an agent in two rooms
// with no triggering room event is rejected with the rooms listed (the
// repair loop feeds that back), the explicit-room form lands on the
// room's stream, and messages of both agents appear there.
func TestRoomSessionEndToEnd(t *testing.T) {
	dir := t.TempDir()
	// Each agent's wake budget is bounded but coalescing makes the
	// exact cycle count timing-dependent; the sleeps have headroom.
	ada := llm.NewScripted(llm.Config{Model: "t"},
		// The session-start wake carries no events: a room-less say
		// from a two-room agent is ambiguous.
		llm.ScriptedResponse{Content: sayAction("we meet at eight")},
		llm.ScriptedResponse{Content: sayRoomAction(t, "the cabinet is set", "cabinet")},
		llm.ScriptedResponse{Content: waitAction(3600000)},
		llm.ScriptedResponse{Content: waitAction(3600000)},
		llm.ScriptedResponse{Content: waitAction(3600000)},
		llm.ScriptedResponse{Content: waitAction(3600000)},
	)
	bo := llm.NewScripted(llm.Config{Model: "t"},
		llm.ScriptedResponse{Content: sayRoomAction(t, "heard", "cabinet")},
		llm.ScriptedResponse{Content: waitAction(3600000)},
		llm.ScriptedResponse{Content: waitAction(3600000)},
		llm.ScriptedResponse{Content: waitAction(3600000)},
	)
	cy := llm.NewScripted(llm.Config{Model: "t"},
		llm.ScriptedResponse{Content: waitAction(3600000)},
		llm.ScriptedResponse{Content: waitAction(3600000)},
	)
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo", "Cy"},
		backends: map[string]llm.Backend{"Ada": ada, "Bo": bo, "Cy": cy},
		private:  true,
		rooms:    roomRooms(t),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runDone := make(chan struct{})
	go func() { _ = r.Run(ctx); close(runDone) }()
	time.Sleep(500 * time.Millisecond)
	r.RequestShutdown()
	<-runDone // no writes after the runner returned: TempDir cleanup is safe

	// The ambiguity was rejected with the rooms listed, and the retry
	// carries that rejection back to the model.
	if len(ada.Calls()) < 2 {
		t.Fatalf("Ada made %d calls, want the rejection to trigger a retry", len(ada.Calls()))
	}
	if !strings.Contains(ada.Calls()[1].System, "say needs a room") ||
		!strings.Contains(ada.Calls()[1].System, "cabinet") ||
		!strings.Contains(ada.Calls()[1].System, "security") {
		t.Fatalf("repair feedback missing:\n%s", ada.Calls()[1].System)
	}

	hub := r.Hub()
	cabinet, err := hub.Observer().AllEvents(ctx, types.RoomStream("cabinet"), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, ev := range cabinet {
		if ev.EventType != types.EventMessage {
			continue
		}
		pl, _ := types.DecodeMessage(ev.Payload)
		seen[pl.Text] = true
	}
	if !seen["the cabinet is set"] || !seen["heard"] {
		t.Fatalf("cabinet messages = %v", seen)
	}
}

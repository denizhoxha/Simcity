package agents

import (
	"context"
	"testing"

	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

// splitPublicBudget: the triggering room gets at least half; the rest is
// split by unseen activity, falling back to demand and then to an even
// split. Deterministic and total (the sum always equals the budget).

func TestSplitPublicBudgetTriggerHalf(t *testing.T) {
	rooms := []string{"cabinet", "security"}
	got := splitPublicBudget(rooms, 100, "cabinet",
		map[string]int{"cabinet": 1, "security": 9},
		map[string]int{"cabinet": 10, "security": 10})
	if got["cabinet"] < 50 {
		t.Fatalf("trigger room got %d, want at least half of 100", got["cabinet"])
	}
	if got["cabinet"]+got["security"] != 100 {
		t.Fatalf("sum = %d, want 100", got["cabinet"]+got["security"])
	}
}

func TestSplitPublicBudgetActivityWeights(t *testing.T) {
	rooms := []string{"a", "b", "c"}
	got := splitPublicBudget(rooms, 90, "",
		map[string]int{"a": 6, "b": 3, "c": 0},
		map[string]int{"a": 1, "b": 1, "c": 1})
	// 6:3 over 90 with c at zero activity... c's weight falls back to
	// demand 1, so weights are 6:3:1 of 90 = 54:27:9.
	if got["a"] != 54 || got["b"] != 27 || got["c"] != 9 {
		t.Fatalf("got %v, want a=54 b=27 c=9", got)
	}
	if got["a"]+got["b"]+got["c"] != 90 {
		t.Fatalf("sum = %d, want 90", got["a"]+got["b"]+got["c"])
	}
}

func TestSplitPublicBudgetEvenFallback(t *testing.T) {
	rooms := []string{"a", "b"}
	got := splitPublicBudget(rooms, 101, "", nil, nil)
	if got["a"]+got["b"] != 101 || got["a"] != 51 || got["b"] != 50 {
		t.Fatalf("even split with remainder = %v", got)
	}
}

func TestSplitPublicBudgetSingleRoom(t *testing.T) {
	got := splitPublicBudget([]string{"lobby"}, 42, "", nil, nil)
	if got["lobby"] != 42 {
		t.Fatalf("single room = %v", got)
	}
}

func hubFor(t *testing.T, roomsJSON string) *world.Hub {
	t.Helper()
	opts := world.BootstrapOptions{DataDir: t.TempDir(), Topic: "t", Agents: []string{"Ada", "Bo"}}
	if roomsJSON != "" {
		cfg, err := types.ParseRoomsConfig([]byte(roomsJSON))
		if err != nil {
			t.Fatal(err)
		}
		opts.Rooms = cfg
	}
	hub, _, err := world.BootstrapSession(context.Background(), opts, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	return hub
}

func TestConsolidationStreamsIncludeRooms(t *testing.T) {
	// The consolidation window covers exactly the streams the agent can
	// read: with a rooms declaration its room streams join the list, and
	// the public stream appears only for lobby members, so a note may
	// cite (and only may cite) events from them.
	plain := &Agent{id: "Ada", hub: hubFor(t, "")}
	if got := plain.consolidationStreams(); len(got) != 5 || got[0] != types.StreamPublic {
		t.Fatalf("no-declaration streams = %v", got)
	}
	// Ada is in cabinet and security but NOT in the lobby: no public
	// stream, both room streams.
	r := &Agent{id: "Ada", hub: hubFor(t, `{"rooms":[{"id":"lobby","members":["Bo"]},{"id":"cabinet","members":["Ada","Bo"]},{"id":"security","members":["Ada"]}]}`)}
	got := r.consolidationStreams()
	var hasPublic, hasCabinet, hasSecurity bool
	for _, s := range got {
		switch s {
		case types.StreamPublic:
			hasPublic = true
		case types.RoomStream("cabinet"):
			hasCabinet = true
		case types.RoomStream("security"):
			hasSecurity = true
		}
	}
	if hasPublic || !hasCabinet || !hasSecurity || len(got) != 6 {
		t.Fatalf("rooms streams = %v", got)
	}
	// Bo is a lobby member: the public stream is back in his window.
	b := &Agent{id: "Bo", hub: r.hub}
	var bPublic bool
	for _, s := range b.consolidationStreams() {
		if s == types.StreamPublic {
			bPublic = true
		}
	}
	if !bPublic {
		t.Fatalf("lobby member's window lacks the public stream")
	}
}

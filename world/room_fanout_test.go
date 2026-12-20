package world_test

import (
	"context"
	"testing"

	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

const fanoutRoomsJSON = `{
  "rooms": [
    { "id": "lobby", "members": ["Ada", "Bo", "Cy"] },
    { "id": "cabinet", "members": ["Ada", "Bo", "Cy", "Dee", "Eli", "Fay"] }
  ]
}`

func fanoutHub(t *testing.T) (*world.Hub, string) {
	t.Helper()
	cfg, err := types.ParseRoomsConfig([]byte(fanoutRoomsJSON))
	if err != nil {
		t.Fatal(err)
	}
	hub, dir, err := bootstrapRooms(t, cfg, "Ada", "Bo", "Cy", "Dee", "Eli", "Fay")
	if err != nil {
		t.Fatal(err)
	}
	return hub, dir
}

// A message in a room of k members sends exactly k-1 wake signals: the
// members except the speaker. Measured on the metrics counter, not
// inferred from queue depths.
func TestRoomWakeFanOutCount(t *testing.T) {
	ctx := context.Background()
	hub, _ := fanoutHub(t)
	m := hub.Metrics()

	before := m.Snapshot().WakeSignalsSent
	if _, err := hub.ApplyDecision(ctx, sayDecision(hub, "Ada", "cabinet hello", "cabinet", nil)); err != nil {
		t.Fatal(err)
	}
	if got := m.Snapshot().WakeSignalsSent - before; got != 5 {
		t.Fatalf("cabinet wake fan-out = %d, want 5 (members minus speaker)", got)
	}

	before = m.Snapshot().WakeSignalsSent
	d := types.Decision{
		DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
		SessionID: hub.SessionID(), AgentID: "Bo",
		Action: types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "lobby hello", Room: "lobby"},
		Stage:  types.StageDecisionPersisted,
	}
	if _, err := hub.ApplyDecision(ctx, d); err != nil {
		t.Fatal(err)
	}
	if got := m.Snapshot().WakeSignalsSent - before; got != 2 {
		t.Fatalf("lobby wake fan-out = %d, want 2 (members minus speaker)", got)
	}
}

// Crash and resume in a rooms session: the durable events survive
// exactly — same event IDs, no losses, no duplicates, per-stream
// sequences contiguous from 1 — and the resumed hub enforces the same
// read boundaries.
func TestRoomResumeIntegrity(t *testing.T) {
	ctx := context.Background()
	hub, dir := fanoutHub(t)
	say := func(agent, text, room string) {
		t.Helper()
		if _, err := hub.ApplyDecision(ctx, sayDecision(hub, agent, text, room, nil)); err != nil {
			t.Fatal(err)
		}
	}
	say("Ada", "cabinet one", "cabinet")
	say("Bo", "lobby one", "lobby")
	say("Cy", "cabinet two", "cabinet")
	say("Dee", "cabinet three", "cabinet")
	if _, err := hub.ApplyDecision(ctx, types.Decision{
		DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
		SessionID: hub.SessionID(), AgentID: "Eli",
		Action: types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Fay", Text: "fanout secret"},
		Stage:  types.StageDecisionPersisted,
	}); err != nil {
		t.Fatal(err)
	}

	type snapshot struct {
		ids  []string
		seqs []int64
	}
	streams := []types.StreamID{types.StreamPublic, types.RoomStream("cabinet"), types.PrivateStream("Fay"), types.PrivateSentStream("Eli")}
	take := func(h *world.Hub) map[string]snapshot {
		out := map[string]snapshot{}
		for _, s := range streams {
			evs, err := h.Observer().AllEvents(ctx, s, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			var snap snapshot
			for _, ev := range evs {
				snap.ids = append(snap.ids, ev.EventID)
				snap.seqs = append(snap.seqs, ev.StreamSeq)
			}
			out[string(s)] = snap
		}
		return out
	}
	preCrash := take(hub)

	// Crash: no graceful stop — a fresh hub over the same data dir.
	hub2, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, SessionID: hub.SessionID(),
		Agents: []string{"Ada", "Bo", "Cy", "Dee", "Eli", "Fay"},
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	if err := hub2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	postCrash := take(hub2)
	for name, want := range preCrash {
		got := postCrash[name]
		if len(want.ids) != len(got.ids) {
			t.Fatalf("stream %s: %d events before crash, %d after (loss or duplication)", name, len(want.ids), len(got.ids))
		}
		for i := range want.ids {
			if want.ids[i] != got.ids[i] || want.seqs[i] != got.seqs[i] {
				t.Fatalf("stream %s event %d differs after resume: %v/%d vs %v/%d", name, i, want.ids[i], want.seqs[i], got.ids[i], got.seqs[i])
			}
			if got.seqs[i] != int64(i+1) {
				t.Fatalf("stream %s: sequence not contiguous at %d: %v", name, i, got.seqs)
			}
		}
	}
	// The resumed hub keeps the same read boundaries: Fay is no lobby
	// member, so the lobby (public) stream stays closed to her.
	if _, err := hub2.ListEventsAfter(ctx, "Fay", types.StreamPublic, 0, 0); err == nil {
		t.Fatal("resumed hub accepted a non-member read of the lobby stream")
	}
	if _, err := hub2.ListEventsAfter(ctx, "Ada", types.RoomStream("cabinet"), 0, 0); err != nil {
		t.Fatalf("resumed hub refused a member read: %v", err)
	}
}

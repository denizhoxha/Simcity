package agents_test

import (
	"context"
	"testing"

	"corridor/agents"
	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

// roomsProbeFixture bootstraps a session with a rooms declaration and
// two room messages that each name Ada:
//
//	cabinet:  Bo — "Ada, the cabinet ledger is at the bank"
//	security: Cy — "Ada, the depot watch rotates at midnight"
func roomsProbeFixture(t *testing.T) (dir, sessionID string) {
	t.Helper()
	dir = t.TempDir()
	ctx := context.Background()
	cfg, err := types.ParseRoomsConfig([]byte(`{
		"rooms": [
			{ "id": "lobby", "members": [] },
			{ "id": "cabinet", "members": ["Ada", "Bo"] },
			{ "id": "security", "members": ["Ada", "Cy"] }
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "rooms probe", Agents: []string{"Ada", "Bo", "Cy"}, Rooms: cfg,
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	say := func(agent, text, room string) {
		t.Helper()
		if _, err := hub.ApplyDecision(ctx, types.Decision{
			DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
			SessionID: hub.SessionID(), AgentID: agent,
			Action: types.Action{SchemaVersion: types.ActionSchemaVersion, Action: types.ActionSay, Text: text, Room: room},
			Stage:  types.StageDecisionPersisted,
		}); err != nil {
			t.Fatal(err)
		}
	}
	say("Bo", "Ada, the cabinet ledger is at the bank", "cabinet")
	say("Cy", "Ada, the depot watch rotates at midnight", "security")
	return dir, hub.SessionID()
}

// The recall probe in a rooms session: the measured prompt is the
// per-room prompt, and the public-addressed class is broken down per
// room — each room reports the message that names Ada there.
func TestRecallProbeRooms(t *testing.T) {
	dir, sessionID := roomsProbeFixture(t)
	ctx := context.Background()
	report, err := agents.RunProbe(ctx, agents.ProbeOptions{
		DataDir: dir, SessionID: sessionID, Personas: personas("Ada", "Bo", "Cy"),
		Agent: "Ada",
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.PublicAddressed.Total != 2 || report.PublicAddressed.Recall != 1.0 {
		t.Fatalf("public addressed = %+v, want 2 messages, full recall", report.PublicAddressed)
	}
	if len(report.PublicAddressedByRoom) != 2 {
		t.Fatalf("per-room breakdown = %+v, want cabinet and security", report.PublicAddressedByRoom)
	}
	cab := report.PublicAddressedByRoom["cabinet"]
	if cab.Total != 1 || cab.Recall != 1.0 {
		t.Fatalf("cabinet = %+v, want the cabinet message present", cab)
	}
	sec := report.PublicAddressedByRoom["security"]
	if sec.Total != 1 || sec.Recall != 1.0 {
		t.Fatalf("security = %+v, want the security message present", sec)
	}
	// The measured breakdown reports the per-room shares of the public
	// section (the probe measures the per-room prompt itself).
	if report.BudgetBreakdown == nil || len(report.BudgetBreakdown.PublicByRoom) != 2 {
		t.Fatalf("breakdown per-room shares missing: %+v", report.BudgetBreakdown)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

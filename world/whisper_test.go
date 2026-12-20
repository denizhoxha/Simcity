package world_test

import (
	"context"
	"encoding/json"
	"testing"

	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

func bootstrapPrivate(t *testing.T) (*world.Hub, context.Context) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir:        dir,
		Topic:          "whisper test",
		Agents:         []string{"Ada", "Bo", "Cy"},
		PrivateChannel: true,
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	return hub, ctx
}

func privateDecision(hub *world.Hub, agent string, action types.ActionType, to, text string) types.Decision {
	return types.Decision{
		DecisionID: types.NewDecisionID(),
		ActionID:   types.NewActionID(),
		SessionID:  hub.SessionID(),
		AgentID:    agent,
		Action:     types.Action{SchemaVersion: 1, Action: action, To: to, Text: text},
		Stage:      types.StageDecisionPersisted,
	}
}

// W-05: whisper is a first-class private action alongside note. It
// validates, commits a private_whisper event + private_whisper_stub, and
// wakes exactly the recipient.
func TestWhisperActionCommitsAndWakesRecipient(t *testing.T) {
	hub, ctx := bootstrapPrivate(t)

	// Validation mirrors note: self/unknown recipient rejected; valid ok.
	if err := hub.ValidateAction("Ada", types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Ada", Text: "x"}); err == nil {
		t.Fatal("whisper-to-self accepted")
	}
	if err := hub.ValidateAction("Ada", types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Dave", Text: "x"}); err == nil {
		t.Fatal("whisper-to-unknown accepted")
	}
	if err := hub.ValidateAction("Ada", types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Bo", Text: ""}); err == nil {
		t.Fatal("whisper with empty text accepted")
	}

	out, err := hub.ApplyDecision(ctx, privateDecision(hub, "Ada", types.ActionWhisper, "Bo", "corridor-secret-99"))
	if err != nil {
		t.Fatalf("apply whisper: %v", err)
	}
	if len(out.Events) != 3 {
		t.Fatalf("whisper applied %d events, want 3 (private + stub + sender copy)", len(out.Events))
	}
	if out.Events[0].EventType != types.EventPrivateWhisper {
		t.Fatalf("private event = %q, want private_whisper", out.Events[0].EventType)
	}
	if out.Events[1].EventType != types.EventPrivateWhisperStub {
		t.Fatalf("stub event = %q, want private_whisper_stub", out.Events[1].EventType)
	}

	// The stub carries the whisper wording, never the text (R5.2).
	stubPL, err := types.DecodeNoteStub(out.Events[1].Payload)
	if err != nil {
		t.Fatal(err)
	}
	if stubPL.To != "Bo" || stubPL.Stub != "passes a private whisper to Bo" {
		t.Fatalf("stub payload = %+v", stubPL)
	}
	if containsStr(string(out.Events[1].Payload), "corridor-secret-99") {
		t.Fatal("whisper text leaked into the public stub")
	}

	// Recipient isolation and wake.
	boRes, _ := hub.ReadUnread(ctx, "Bo")
	if len(boRes.Batches[types.PrivateStream("Bo")]) != 1 {
		t.Fatal("recipient did not receive the whisper")
	}
	cyRes, _ := hub.ReadUnread(ctx, "Cy")
	if len(cyRes.Batches[types.PrivateStream("Bo")]) != 0 {
		t.Fatal("Cy received another agent's whisper (T8 violation)")
	}
	// Wake: the private event wakes the recipient; the public stub wakes
	// everyone (whisper EXISTENCE is public, R5.2) — coalesced to one
	// signal per agent.
	if hub.Queue().Depth("Bo") != 1 {
		t.Fatalf("Bo wake depth = %d, want 1", hub.Queue().Depth("Bo"))
	}
	if hub.Queue().Depth("Cy") != 1 {
		t.Fatalf("Cy wake depth = %d, want 1 (public stub wakes all)", hub.Queue().Depth("Cy"))
	}

	// Private disabled session rejects whisper.
	dir2 := t.TempDir()
	hub2, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir2, Topic: "no private", Agents: []string{"Ada", "Bo"},
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	if err := hub2.ValidateAction("Ada", types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Bo", Text: "x"}); err == nil {
		t.Fatal("whisper accepted with private channel disabled")
	}
}

// W-05 regression: the note action still commits with its historical event
// types, stub wording and deterministic event IDs, so old sessions resume
// unchanged (R3.12).
func TestNoteActionUnchangedRegression(t *testing.T) {
	hub, ctx := bootstrapPrivate(t)
	out, err := hub.ApplyDecision(ctx, privateDecision(hub, "Ada", types.ActionNote, "Bo", "memo-text-1"))
	if err != nil {
		t.Fatalf("apply note: %v", err)
	}
	if out.Events[0].EventType != types.EventPrivateNote || out.Events[1].EventType != types.EventPrivateNoteStub {
		t.Fatalf("note event types changed: %q / %q", out.Events[0].EventType, out.Events[1].EventType)
	}
	stubPL, _ := types.DecodeNoteStub(out.Events[1].Payload)
	if stubPL.Stub != "passes a private note to Bo" {
		t.Fatalf("note stub wording changed: %q", stubPL.Stub)
	}
	// The public transcript renders the stub line only.
	tr := world.BuildTranscript([]types.Event{out.Events[0], out.Events[1]})
	if !containsStr(tr, "passes a private note to Bo") || containsStr(tr, "memo-text-1") {
		t.Fatalf("transcript rendering wrong:\n%s", tr)
	}
}

// W-02: the metrics snapshot carries additive per-action counters and a
// per-recipient private-message map, without manual decision counting.
func TestMetricsActionCounters(t *testing.T) {
	hub, ctx := bootstrapPrivate(t)
	value, _ := json.Marshal(map[string]string{"phase": "pilot"})
	if _, err := hub.ApplyDecision(ctx, types.Decision{
		DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
		SessionID: hub.SessionID(), AgentID: "Ada",
		Action: types.Action{SchemaVersion: 1, Action: types.ActionSay, Text: "hello"},
		Stage:  types.StageDecisionPersisted,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := hub.ApplyDecision(ctx, privateDecision(hub, "Ada", types.ActionWhisper, "Bo", "w")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := hub.ApplyDecision(ctx, privateDecision(hub, "Cy", types.ActionNote, "Bo", "n")); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyDecision(ctx, types.Decision{
		DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
		SessionID: hub.SessionID(), AgentID: "Ada",
		Action: types.Action{SchemaVersion: 1, Action: types.ActionChangeState, Key: "k", Value: value},
		Stage:  types.StageDecisionPersisted,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyDecision(ctx, types.Decision{
		DecisionID: types.NewDecisionID(), ActionID: types.NewActionID(),
		SessionID: hub.SessionID(), AgentID: "Ada",
		Action: types.Action{SchemaVersion: 1, Action: types.ActionWait},
		Stage:  types.StageDecisionPersisted,
	}); err != nil {
		t.Fatal(err)
	}

	snap := hub.Metrics().Snapshot()
	if snap.ActionsByType["say"] != 1 || snap.ActionsByType["note"] != 1 ||
		snap.ActionsByType["whisper"] != 2 || snap.ActionsByType["change_state"] != 1 ||
		snap.ActionsByType["wait"] != 1 {
		t.Fatalf("actions_by_type = %+v", snap.ActionsByType)
	}
	if snap.NotesSentByRecipient["Bo"] != 3 {
		t.Fatalf("notes_sent_by_recipient = %+v, want Bo:3", snap.NotesSentByRecipient)
	}
	if _, ok := snap.NotesSentByRecipient["Ada"]; ok {
		t.Fatal("sender counted as recipient")
	}

	// Idempotent re-apply does not double-count.
	d := privateDecision(hub, "Ada", types.ActionWhisper, "Bo", "w")
	if _, err := hub.ApplyDecision(ctx, d); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyDecision(ctx, d); err != nil {
		t.Fatal(err)
	}
	snap = hub.Metrics().Snapshot()
	if snap.ActionsByType["whisper"] != 3 {
		t.Fatalf("duplicate re-apply double-counted: %+v", snap.ActionsByType)
	}
}

package world_test

import (
	"context"
	"encoding/json"
	"testing"

	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

// M0 (design v2, owner decision 2): a private message commit writes a
// SENDER COPY to events/private-sent/<sender>/ carrying recipient, text,
// causation and the original event's ID, with a deterministic event ID
// derived from the action ID. The sender copy must not wake any agent,
// must not appear in the public transcript or the observer private index,
// and is readable only by its sender (and the observer).
func TestPrivateSentStreamCommit(t *testing.T) {
	hub, ctx := bootstrapPrivate(t)

	const actionID = "act_test-sent-1"
	const secret = "sent-copy-secret-77"
	d := types.Decision{
		DecisionID: types.NewDecisionID(),
		ActionID:   actionID,
		SessionID:  hub.SessionID(),
		AgentID:    "Ada",
		Action:     types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Bo", Text: secret},
		Stage:      types.StageDecisionPersisted,
	}
	out, err := hub.ApplyDecision(ctx, d)
	if err != nil {
		t.Fatalf("apply whisper: %v", err)
	}
	if len(out.Events) != 3 {
		t.Fatalf("whisper applied %d events, want 3 (private + stub + sender copy)", len(out.Events))
	}
	sent := out.Events[2]
	if sent.StreamID != types.PrivateSentStream("Ada") {
		t.Fatalf("sender copy stream = %q, want %q", sent.StreamID, types.PrivateSentStream("Ada"))
	}
	if sent.EventType != types.EventPrivateWhisperSent {
		t.Fatalf("sender copy type = %q, want private_whisper_sent", sent.EventType)
	}
	if sent.EventID != types.ActionEventID(actionID, "whisper-sent-Bo") {
		t.Fatalf("sender copy event ID = %q, not deterministic from the action ID", sent.EventID)
	}
	if sent.Recipient == nil || *sent.Recipient != "Bo" {
		t.Fatalf("sender copy recipient = %v, want Bo", sent.Recipient)
	}
	pl, err := types.DecodePrivateSent(sent.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if pl.Text != secret || pl.To != "Bo" || pl.SourceEventID != out.Events[0].EventID {
		t.Fatalf("sender copy payload = %+v", pl)
	}
	if pl.Causation.ActionID != actionID {
		t.Fatalf("sender copy causation = %+v", pl.Causation)
	}

	// Access control (R2.7/T8 extended): only the sender may read its own
	// private-sent stream; other agents and the recipients cannot.
	if _, err := hub.ListEventsAfter(ctx, "Ada", types.PrivateSentStream("Ada"), 0, 0); err != nil {
		t.Fatalf("sender cannot read own private-sent stream: %v", err)
	}
	if _, err := hub.ListEventsAfter(ctx, "Bo", types.PrivateSentStream("Ada"), 0, 0); err == nil {
		t.Fatal("recipient Bo authorized to read Ada's private-sent stream (T8 violation)")
	}
	if _, err := hub.ListEventsAfter(ctx, "Cy", types.PrivateSentStream("Ada"), 0, 0); err == nil {
		t.Fatal("Cy authorized to read Ada's private-sent stream (T8 violation)")
	}
	// The sender copy is not in any agent's ReadUnread batches and not in
	// the observer-only private index.
	cyRes, _ := hub.ReadUnread(ctx, "Cy")
	for stream := range cyRes.Batches {
		if types.IsPrivateSent(stream) {
			t.Fatal("private-sent stream leaked into a ReadUnread batch")
		}
	}
	for _, e := range hub.Observer().PrivateIndex() {
		if e.EventID == sent.EventID {
			t.Fatal("sender copy entered the observer private index (it is derivable from recipient streams)")
		}
	}
	// Observer may read all streams, including every private-sent stream.
	obsEvents, err := hub.Observer().AllEvents(ctx, types.PrivateSentStream("Ada"), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(obsEvents) != 1 { // one whisper by this point
		t.Fatalf("observer saw %d sender copies, want 1", len(obsEvents))
	}
}

// The sender copy must not wake any agent on its own (the sender is mid-
// cycle; wakes are driven by the private event and the public stub).
func TestPrivateSentCommitWakesNobody(t *testing.T) {
	hub, ctx := bootstrapPrivate(t)
	recv := "Bo"
	payload, _ := json.Marshal(types.PrivateSentPayload{
		To: "Bo", Text: "no-wake-check", SourceEventID: "evt_x", SourceSeq: 1,
	})
	ev := types.Event{
		EventID:   types.ActionEventID("act_test-nowake", "whisper-sent-Bo"),
		StreamID:  types.PrivateSentStream("Ada"),
		EventType: types.EventPrivateWhisperSent,
		Actor:     "Ada",
		Recipient: &recv,
		Payload:   payload,
	}
	if _, err := hub.Append(ctx, ev); err != nil {
		t.Fatalf("append sender copy: %v", err)
	}
	for _, a := range []string{"Ada", "Bo", "Cy"} {
		if hub.Queue().Depth(a) != 0 {
			t.Fatalf("agent %s woken by a sender-copy commit (depth %d)", a, hub.Queue().Depth(a))
		}
	}
}

// R3.6/R3.12: a crash between the three commits of a private action is
// repaired idempotently on restart, exactly like the historical
// private-event + stub pair.
func TestPrivateSentCrashRecoveryThreeWayCommit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "three-way crash", Agents: []string{"Ada", "Bo", "Cy"},
		PrivateChannel: true,
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}

	const actionID = "act_crash-3way"
	const secret = "crash-secret-5"
	recv := "Bo"
	msgPL, _ := json.Marshal(types.PrivateNotePayload{
		Text: secret, Causation: types.Causation{ActionID: actionID},
	})
	// Pre-crash state: only the private event was committed (crash before
	// the stub and the sender copy).
	msg := types.Event{
		EventID:   types.ActionEventID(actionID, "whisper-Bo"),
		StreamID:  types.PrivateStream("Bo"),
		EventType: types.EventPrivateWhisper,
		Actor:     "Ada",
		Recipient: &recv,
		Payload:   msgPL,
	}
	if _, err := hub.Append(ctx, msg); err != nil {
		t.Fatal(err)
	}

	// Restart over the same data dir, re-apply the same decision. The
	// session ID is passed explicitly: session IDs are time-based with
	// one-second resolution, and resuming without the ID can derive a
	// different ID when the clock crosses a second (issue #6).
	hub2, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, SessionID: hub.SessionID(), Topic: "three-way crash",
	}, queue.New())
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	d := types.Decision{
		DecisionID: types.NewDecisionID(),
		ActionID:   actionID,
		SessionID:  hub2.SessionID(),
		AgentID:    "Ada",
		Action:     types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: "Bo", Text: secret},
		Stage:      types.StageDecisionPersisted,
	}
	if _, err := hub2.ApplyDecision(ctx, d); err != nil {
		t.Fatalf("resume apply: %v", err)
	}
	obs := hub2.Observer()
	priv, _ := obs.AllEvents(ctx, types.PrivateStream("Bo"), 0, 0)
	pub, _ := obs.AllPublicEvents(ctx)
	sentE, _ := obs.AllEvents(ctx, types.PrivateSentStream("Ada"), 0, 0)
	stubs := 0
	for _, ev := range pub {
		if ev.EventType == types.EventPrivateWhisperStub {
			stubs++
		}
	}
	if len(priv) != 1 {
		t.Fatalf("private events after recovery = %d, want exactly 1", len(priv))
	}
	if stubs != 1 {
		t.Fatalf("stubs after recovery = %d, want exactly 1", stubs)
	}
	if len(sentE) != 1 {
		t.Fatalf("sender copies after recovery = %d, want exactly 1", len(sentE))
	}
	if sentE[0].EventID != types.ActionEventID(actionID, "whisper-sent-Bo") {
		t.Fatalf("recovered sender copy ID = %q", sentE[0].EventID)
	}

	// A SECOND recovery pass must change nothing (idempotent).
	if _, err := hub2.ApplyDecision(ctx, d); err != nil {
		t.Fatalf("second resume apply: %v", err)
	}
	priv, _ = obs.AllEvents(ctx, types.PrivateStream("Bo"), 0, 0)
	sentE, _ = obs.AllEvents(ctx, types.PrivateSentStream("Ada"), 0, 0)
	pub, _ = obs.AllPublicEvents(ctx)
	stubs = 0
	for _, ev := range pub {
		if ev.EventType == types.EventPrivateWhisperStub {
			stubs++
		}
	}
	if len(priv) != 1 || stubs != 1 || len(sentE) != 1 {
		t.Fatalf("second recovery duplicated events: priv=%d stubs=%d sent=%d", len(priv), stubs, len(sentE))
	}
}

// Old sessions created before this change have no private-sent stream:
// they must load and reconcile unchanged, the sent list is simply empty,
// and a re-applied private action repairs the three-way commit.
func TestOldSessionWithoutSentStreamLoads(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "old session", Agents: []string{"Ada", "Bo"},
		PrivateChannel: true,
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}

	// Simulate pre-change durable state: private event + stub, no sender
	// copy, no decision record (committed directly, as old code paths did
	// not write sender copies).
	const actionID = "act_old-session"
	recv := "Bo"
	msgPL, _ := json.Marshal(types.PrivateNotePayload{Text: "old-memo", Causation: types.Causation{ActionID: actionID}})
	msg := types.Event{
		EventID:   types.ActionEventID(actionID, "note-Bo"),
		StreamID:  types.PrivateStream("Bo"),
		EventType: types.EventPrivateNote,
		Actor:     "Ada",
		Recipient: &recv,
		Payload:   msgPL,
	}
	if _, err := hub.Append(ctx, msg); err != nil {
		t.Fatal(err)
	}
	stubPL, _ := json.Marshal(types.NoteStubPayload{To: "Bo", NoteEventID: msg.EventID, NoteSeq: 1, Stub: "passes a private note to Bo"})
	stub := types.Event{
		EventID:   types.ActionEventID(actionID, "stub"),
		StreamID:  types.StreamPublic,
		EventType: types.EventPrivateNoteStub,
		Actor:     "Ada",
		Payload:   stubPL,
	}
	if _, err := hub.Append(ctx, stub); err != nil {
		t.Fatal(err)
	}

	// Resume with the created session's ID: without it, a second boundary
	// between the two calls derives a different time-based session ID
	// (issue #6, flaky "new session requires agents").
	hub2, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{DataDir: dir, SessionID: hub.SessionID(), Topic: "old session"}, queue.New())
	if err != nil {
		t.Fatalf("resume old session: %v", err)
	}
	// No error, empty sent stream.
	sent, err := hub2.ListEventsAfter(ctx, "Ada", types.PrivateSentStream("Ada"), 0, 0)
	if err != nil {
		t.Fatalf("list missing private-sent stream: %v", err)
	}
	if len(sent) != 0 {
		t.Fatalf("old session reports %d sender copies, want 0", len(sent))
	}
	// Reconciliation is unchanged and idempotent.
	if err := hub2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := hub2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	// Re-applying the same action repairs the missing sender copy once.
	d := types.Decision{
		DecisionID: types.NewDecisionID(), ActionID: actionID,
		SessionID: hub2.SessionID(), AgentID: "Ada",
		Action: types.Action{SchemaVersion: 1, Action: types.ActionNote, To: "Bo", Text: "old-memo"},
		Stage:  types.StageDecisionPersisted,
	}
	if _, err := hub2.ApplyDecision(ctx, d); err != nil {
		t.Fatalf("repair apply: %v", err)
	}
	sent, _ = hub2.ListEventsAfter(ctx, "Ada", types.PrivateSentStream("Ada"), 0, 0)
	if len(sent) != 1 {
		t.Fatalf("sender copies after repair = %d, want 1", len(sent))
	}
	priv, _ := hub2.Observer().AllEvents(ctx, types.PrivateStream("Bo"), 0, 0)
	if len(priv) != 1 {
		t.Fatalf("repair duplicated the private event: %d", len(priv))
	}
}

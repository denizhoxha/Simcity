package agents_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"corridor/llm"
	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

// M0 (design v2): the prompt gains "## Your private exchanges" listing
// the private messages the agent received AND sent, in sequence order.
// The sender sees its own sent text on a later cycle; the recipient still
// sees a received whisper two or more cycles later; a third agent's
// prompt contains neither (T8 extended to the sender-copy stream and the
// new section).
func TestPrivateExchangesPromptSection(t *testing.T) {
	dir := t.TempDir()
	const secret = "private-exchanges-secret-31"

	// Ada: whisper the secret, then keep cycling (self-wakes) until stop —
	// every prompt after the first must carry the sent text.
	ada := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: whisperAction("Bo", secret)},
		llm.ScriptedResponse{Content: waitAction(0)},
		llm.ScriptedResponse{Content: waitAction(0)},
		llm.ScriptedResponse{Content: waitAction(0)},
		llm.ScriptedResponse{Content: stopAction()},
	)
	// Bo: on the session-start wake the world may still be empty — keep
	// self-waking until the whisper arrives, ack it once, then wait long
	// so the session completes via Ada. Marker-based (not sequential)
	// responses so extra coalesced wakes never exhaust the script.
	bo := llm.NewScripted(llm.Config{},
		// Order matters: the private exchanges section keeps the secret in
		// Bo's prompt forever (design v2 M0), so the ack marker — which
		// only appears AFTER the first sight of the secret — is matched
		// before the secret itself.
		llm.ScriptedResponse{MatchOn: "(no private messages yet)", Content: waitAction(0)},
		llm.ScriptedResponse{MatchOn: "ack privately received", Content: waitAction(60000)},
		llm.ScriptedResponse{MatchOn: secret, Content: sayAction("ack privately received")},
	)
	// Cy: never receives anything private; must never see the secret. The
	// marker is in every prompt, so Cy waits deterministically however
	// many wakes arrive.
	cy := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{MatchOn: "## Your private exchanges", Content: waitAction(60000)},
	)

	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo", "Cy"},
		backends: map[string]llm.Backend{"Ada": ada, "Bo": bo, "Cy": cy},
		private:  true,
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	ctx := context.Background()

	// The sender-copy event exists on disk under events/private-sent/Ada/.
	sentDir := filepath.Join(dir, r.SessionID(), "events", "private-sent", "Ada")
	if _, err := os.Stat(sentDir); err != nil {
		t.Fatalf("events/private-sent/Ada missing: %v", err)
	}
	sentEvents, err := r.Hub().Observer().AllEvents(ctx, types.PrivateSentStream("Ada"), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(sentEvents) != 1 || sentEvents[0].EventType != types.EventPrivateWhisperSent {
		t.Fatalf("sender-copy events = %+v, want one private_whisper_sent", sentEvents)
	}
	pl, err := types.DecodePrivateSent(sentEvents[0].Payload)
	if err != nil || pl.Text != secret || pl.To != "Bo" {
		t.Fatalf("sender-copy payload decode = %+v, err %v", pl, err)
	}

	// Sender: every prompt after the whisper carries the sent text under
	// the new section, and there is more than one such cycle.
	sentCalls, laterCalls := 0, 0
	for _, call := range ada.Calls() {
		if strings.Contains(call.User, "You whispered to Bo: "+secret) {
			sentCalls++
			if !strings.Contains(call.User, "## Your private exchanges") {
				t.Fatal("sent text rendered outside the private exchanges section")
			}
		}
		laterCalls++
	}
	if sentCalls < 2 {
		t.Fatalf("Ada saw her own sent text in %d of %d prompts, want >= 2 (later cycles)", sentCalls, laterCalls)
	}

	// Recipient: Bo saw the received whisper in its first cycle after the
	// whisper AND on later cycles (after the cursor passed it), phrased
	// "whispered to you".
	boSightings := 0
	for _, call := range bo.Calls() {
		if strings.Contains(call.User, "Ada whispered to you: "+secret) {
			boSightings++
		}
	}
	if boSightings < 2 {
		t.Fatalf("Bo saw the received whisper in %d prompts, want >= 2 (first + later cycles); calls=%d", boSightings, len(bo.Calls()))
	}

	// T8 extended: Cy's prompts contain neither secret — neither what Bo
	// received nor anything addressed to Bo.
	for _, call := range cy.Calls() {
		if strings.Contains(call.System+call.User, secret) {
			t.Fatal("private text leaked into Cy's prompt (T8 violation)")
		}
		if strings.Contains(call.User, "## Your private exchanges\nYou ") {
			t.Fatal("Cy's prompt claims private exchanges it never had")
		}
	}

	// Session completed normally.
	if st, _ := r.Hub().SessionStatus(); st != types.SessionCompleted {
		t.Fatalf("session = %s", st)
	}
}

// Sessions created before the sender-copy stream existed: the section
// shows received messages only, with no error, and the recipient never
// sees sent phrasing it cannot have.
func TestPrivateExchangesOldSessionFixture(t *testing.T) {
	dir := t.TempDir()
	const noteText = "old-session-memo-19"
	const actionID = "act_old_fixture"

	ctx := context.Background()
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: dir, Topic: "old fixture", Agents: []string{"Ada", "Bo"},
		PrivateChannel: true,
	}, queue.New())
	if err != nil {
		t.Fatal(err)
	}
	recv := "Bo"
	msgPL, _ := json.Marshal(types.PrivateNotePayload{Text: noteText, Causation: types.Causation{ActionID: actionID}})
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
	sessionID := hub.SessionID()

	// Resume a runner over the pre-change session: Bo wakes on the private
	// event and waits; Ada wakes on the stub and stops.
	bo := llm.NewScripted(llm.Config{}, llm.ScriptedResponse{Content: waitAction(60000)})
	ada := llm.NewScripted(llm.Config{}, llm.ScriptedResponse{Content: stopAction()})
	r := newRunner(t, dir, testRunnerOpts{
		agents:    []string{"Ada", "Bo"},
		backends:  map[string]llm.Backend{"Ada": ada, "Bo": bo},
		private:   true,
		sessionID: sessionID,
	})
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run on old-session fixture: %v", err)
	}

	boCalls := bo.Calls()
	if len(boCalls) == 0 {
		t.Fatal("Bo never ran a cycle on the resumed session")
	}
	prompt := boCalls[0].User
	if !strings.Contains(prompt, "## Your private exchanges") {
		t.Fatal("old-session prompt lacks the private exchanges section")
	}
	if !strings.Contains(prompt, "Ada noted to you: "+noteText) {
		t.Fatalf("old-session prompt missing the received note:\n%s", prompt)
	}
	if strings.Contains(prompt, "You noted") || strings.Contains(prompt, "You whispered") {
		t.Fatal("old-session prompt claims sent messages that do not exist")
	}
	// Ada (the sender of the historical note) has no sent copy either.
	for _, call := range ada.Calls() {
		if strings.Contains(call.User, noteText) {
			t.Fatal("sender saw historical note text with no sender copy")
		}
	}
	if st, _ := r.Hub().SessionStatus(); st != types.SessionCompleted {
		t.Fatalf("session = %s", st)
	}
}

package agents_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"corridor/agents"
	"corridor/llm"
	"corridor/types"
)

func whisperAction(to, text string) string {
	b, _ := json.Marshal(types.Action{SchemaVersion: 1, Action: types.ActionWhisper, To: to, Text: text})
	return string(b)
}

// T8 regression for the whisper action (W-05/W-03): a whisper decision
// commits a private_whisper event + public stub; the public transcript
// carries the stub line only; the text appears ONLY under
// events/private/<recipient>/; and no other agent's prompt ever contains
// the private text.
func TestT8WhisperActionPrivacy(t *testing.T) {
	dir := t.TempDir()
	secret := "corridor-secret-99"
	ada := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{Content: whisperAction("Bo", secret)},
		llm.ScriptedResponse{Content: stopAction()},
	)
	bo := llm.NewScripted(llm.Config{},
		// Order matters: the private exchanges section keeps the whisper
		// text in Bo's prompt forever (design v2 M0), so the ack marker —
		// which only ever appears AFTER the first cycle — is matched first.
		llm.ScriptedResponse{MatchOn: "ack privately received", Content: stopAction()},
		llm.ScriptedResponse{MatchOn: secret, Content: sayAction("ack privately received")},
		llm.ScriptedResponse{Content: waitAction(50)},
	)
	cy := llm.NewScripted(llm.Config{},
		llm.ScriptedResponse{MatchOn: "ack privately received", Content: stopAction()},
		llm.ScriptedResponse{Content: waitAction(50)},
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
	obs := r.Hub().Observer()

	// The private whisper exists exactly once, under the recipient's stream
	// on disk (events/private/<recipient>/).
	privEvents, err := obs.AllEvents(ctx, types.PrivateStream("Bo"), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(privEvents) != 1 || privEvents[0].EventType != types.EventPrivateWhisper {
		t.Fatalf("private events = %+v, want one private_whisper", privEvents)
	}
	pl, _ := types.DecodePrivateNote(privEvents[0].Payload)
	if pl.Text != secret {
		t.Fatalf("private text = %q", pl.Text)
	}
	privDir := filepath.Join(dir, r.SessionID(), "events", "private", "Bo")
	if _, err := os.Stat(privDir); err != nil {
		t.Fatalf("events/private/Bo missing: %v", err)
	}

	// The public stream carries the whisper stub only — no secret text.
	public, _ := obs.AllPublicEvents(ctx)
	stubs := 0
	for _, ev := range public {
		if ev.EventType == types.EventPrivateWhisperStub {
			stubs++
			if strings.Contains(string(ev.Payload), secret) {
				t.Fatal("whisper text leaked into a public stub (T8 violation)")
			}
			if !strings.Contains(string(ev.Payload), "passes a private whisper to Bo") {
				t.Fatalf("stub wording wrong: %s", ev.Payload)
			}
		}
		if strings.Contains(string(ev.Payload), secret) {
			t.Fatal("whisper text leaked into the public stream (T8 violation)")
		}
	}
	if stubs != 1 {
		t.Fatalf("public whisper stubs = %d, want 1", stubs)
	}

	// Prompt-context privacy (T8, extended for design v2 M0): the private
	// text appears only in the SENDER's prompt (its own sent copy under
	// "You whispered to ...") and the RECIPIENT's prompt. A third agent
	// never sees it.
	for _, call := range cy.Calls() {
		if strings.Contains(call.System+call.User, secret) {
			t.Fatal("private content leaked into Cy's prompt (T8 violation)")
		}
	}
	boSaw := false
	for _, call := range bo.Calls() {
		if strings.Contains(call.User, secret) {
			boSaw = true
		}
	}
	if !boSaw {
		t.Fatal("recipient Bo never saw the whisper — isolation too strict?")
	}
	// The sender sees its OWN sent text under the private exchanges section.
	adaSawSent := false
	for _, call := range ada.Calls() {
		if strings.Contains(call.User, "You whispered to Bo: "+secret) {
			adaSawSent = true
		}
	}
	if !adaSawSent {
		t.Fatal("sender Ada never saw her own sent whisper text")
	}

	// The public transcript shows the stub line only, never the text.
	tr, err := os.ReadFile(filepath.Join(dir, r.SessionID(), "projections", "public", "conversation.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(tr), secret) {
		t.Fatal("whisper text leaked into the public transcript")
	}
	if !strings.Contains(string(tr), "passes a private whisper to Bo") {
		t.Fatalf("transcript lacks the whisper stub line:\n%s", tr)
	}

	// Session completed normally.
	if st, _ := r.Hub().SessionStatus(); st != types.SessionCompleted {
		t.Fatalf("session = %s", st)
	}
}

// W-05(d): the decision prompt offers BOTH private actions with their
// distinct registers, and neither appears when the private channel is off.
func TestPromptOffersNoteAndWhisperRegisters(t *testing.T) {
	run := func(t *testing.T, private bool) string {
		t.Helper()
		dir := t.TempDir()
		backend := llm.NewScripted(llm.Config{}, llm.ScriptedResponse{Content: stopAction()})
		r := newRunner(t, dir, testRunnerOpts{
			agents:   []string{"Ada"},
			backends: map[string]llm.Backend{"Ada": backend},
			private:  private,
		})
		if err := runWithTimeout(t, r, 30*time.Second); err != nil {
			t.Fatalf("Run: %v", err)
		}
		calls := backend.Calls()
		if len(calls) == 0 {
			t.Fatal("no LLM call recorded")
		}
		return calls[0].System
	}

	t.Run("private channel on", func(t *testing.T) {
		sys := run(t, true)
		for _, want := range []string{
			`{"schema_version":1,"action":"note","to":"<agent name>","text":"..."}`,
			`{"schema_version":1,"action":"whisper","to":"<agent name>","text":"..."}`,
			"- note: leave a short private written message for exactly one other agent",
			"a record, a memo, a matter of record",
			"- whisper: pass a private message to exactly one other agent",
			"spoken in confidence, settled in the corridor",
		} {
			if !strings.Contains(sys, want) {
				t.Fatalf("system prompt missing %q", want)
			}
		}
	})

	t.Run("private channel off", func(t *testing.T) {
		sys := run(t, false)
		if strings.Contains(sys, "whisper") || strings.Contains(sys, "\"action\":\"note\"") {
			t.Fatal("private actions offered with the private channel disabled")
		}
	})
}

// W-01: a persona with a decision-guidance override keeps its dossier AND
// receives the guidance in the same prompt.
func TestPromptIncludesDossierAndGuidance(t *testing.T) {
	dir := t.TempDir()
	backend := llm.NewScripted(llm.Config{}, llm.ScriptedResponse{Content: stopAction()})
	cfg := agents.RunnerConfig{
		DataDir: dir,
		Topic:   "guidance test",
		Personas: map[string]*types.Persona{
			"Ada": {
				Name: "Ada",
				Files: map[string]string{
					"profile.md":           "# Ada\nTest agent.",
					"decision-guidance.md": "WHISPER-TRIGGER-MARKER: whisper to Bo before he commits.",
				},
				Version: "v-test-ada",
			},
		},
		Backends:               map[string]llm.Backend{"Ada": backend},
		PrivateChannel:         true,
		SkipLLMCheck:           true,
		RetryBackoff:           5 * time.Millisecond,
		MaxConsecutiveFailures: 3,
		MaxRepairAttempts:      2,
	}
	r, err := agents.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := runWithTimeout(t, r, 30*time.Second); err != nil {
		t.Fatalf("Run: %v", err)
	}
	calls := backend.Calls()
	if len(calls) == 0 {
		t.Fatal("no LLM call recorded")
	}
	sys := calls[0].System
	if !strings.Contains(sys, "WHISPER-TRIGGER-MARKER") {
		t.Fatal("decision guidance missing from the prompt")
	}
	if !strings.Contains(sys, "Test agent.") {
		t.Fatal("dossier missing from the prompt when guidance is present")
	}
	if !strings.Contains(sys, "## Decision guidance") {
		t.Fatal("guidance not rendered under its own section")
	}
}

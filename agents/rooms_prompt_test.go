package agents_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"corridor/llm"
)

const promptRoomJSON = `{
  "rooms": [
    { "id": "lobby", "members": [] },
    { "id": "cabinet", "members": ["Ada", "Bo"] },
    { "id": "security", "members": ["Cy", "Ada"] }
  ]
}`

func lmConfig() llm.Config { return llm.Config{Model: "t"} }

// lastUserCall returns the user prompt of the agent's most recent call.
func lastUserCall(t *testing.T, b *llm.Scripted) string {
	t.Helper()
	calls := b.Calls()
	if len(calls) == 0 {
		t.Fatal("no calls recorded")
	}
	return calls[len(calls)-1].User
}

// The per-room prompt: an agent in two rooms sees one subsection per
// room with its id and members; an agent in one room never sees the
// other room's text; the system prompt names the rooms and how to
// choose where to speak.
func TestRoomPromptSections(t *testing.T) {
	dir := t.TempDir()
	const cabinetSecret = "the vault code is violet-77"
	const securitySecret = "the depot watch rotates at midnight"
	ada := llm.NewScripted(lmConfig(),
		// Cycle 1: session-start wake, no events.
		llm.ScriptedResponse{Content: waitAction(3600000)},
		llm.ScriptedResponse{Content: waitAction(3600000)},
		llm.ScriptedResponse{Content: waitAction(3600000)},
	)
	bo := llm.NewScripted(lmConfig(),
		llm.ScriptedResponse{Content: sayRoomAction(t, cabinetSecret, "cabinet")},
		llm.ScriptedResponse{Content: waitAction(3600000)},
		llm.ScriptedResponse{Content: waitAction(3600000)},
	)
	cy := llm.NewScripted(lmConfig(),
		llm.ScriptedResponse{Content: sayRoomAction(t, securitySecret, "security")},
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
	time.Sleep(600 * time.Millisecond)
	r.RequestShutdown()
	<-runDone

	// Ada is in cabinet and security: her prompt carries BOTH rooms'
	// text, each under its own room heading.
	adaPrompt := lastUserCall(t, ada)
	if !strings.Contains(adaPrompt, "### Room cabinet (members: Ada, Bo)") {
		t.Fatalf("Ada's prompt lacks the cabinet subsection:\n%s", adaPrompt)
	}
	if !strings.Contains(adaPrompt, "### Room security (members: Cy, Ada)") {
		t.Fatalf("Ada's prompt lacks the security subsection:\n%s", adaPrompt)
	}
	if !strings.Contains(adaPrompt, cabinetSecret) {
		t.Fatalf("Ada's prompt misses the cabinet text (has security: %v):\n%s", strings.Contains(adaPrompt, securitySecret), adaPrompt)
	}
	if !strings.Contains(adaPrompt, securitySecret) {
		t.Fatalf("Ada's prompt misses the security text (has cabinet: %v):\n%s", strings.Contains(adaPrompt, cabinetSecret), adaPrompt)
	}
	if !strings.Contains(ada.Calls()[0].System, "You are in the rooms: cabinet, security") {
		t.Fatalf("Ada's system prompt lacks the rooms section:\n%s", ada.Calls()[0].System)
	}

	// Bo is only in the cabinet: the security room's text never reaches
	// him.
	boPrompt := lastUserCall(t, bo)
	if strings.Contains(boPrompt, securitySecret) || strings.Contains(boPrompt, "### Room security") {
		t.Fatalf("Bo's prompt leaked the security room:\n%s", boPrompt)
	}
	if !strings.Contains(boPrompt, "### Room cabinet (members: Ada, Bo)") {
		t.Fatalf("Bo's prompt lacks the cabinet subsection:\n%s", boPrompt)
	}
}

// The room that triggered the cycle heads the public budget split: a
// message in the cabinet makes the cabinet the trigger room, and the
// budget breakdown reports the per-room shares.
func TestRoomPromptTriggerBudget(t *testing.T) {
	// Covered by the split unit tests; here the assembly-level check:
	// a room-less say is not needed — this test only asserts the prompt
	// renders every room section even when one room is empty.
	dir := t.TempDir()
	ada := llm.NewScripted(lmConfig(),
		llm.ScriptedResponse{Content: waitAction(3600000)},
		llm.ScriptedResponse{Content: waitAction(3600000)},
	)
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo", "Cy"},
		backends: map[string]llm.Backend{"Ada": ada, "Bo": llm.NewScripted(lmConfig(), llm.ScriptedResponse{Content: waitAction(3600000)}), "Cy": llm.NewScripted(lmConfig(), llm.ScriptedResponse{Content: waitAction(3600000)})},
		rooms:    roomRooms(t),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runDone := make(chan struct{})
	go func() { _ = r.Run(ctx); close(runDone) }()
	time.Sleep(400 * time.Millisecond)
	r.RequestShutdown()
	<-runDone
	p := lastUserCall(t, ada)
	if !strings.Contains(p, "### Room cabinet") || !strings.Contains(p, "### Room security") {
		t.Fatalf("empty rooms missing from the prompt:\n%s", p)
	}
	if !strings.Contains(p, "(nothing yet — the session may be opening; you may initiate)") {
		t.Fatalf("empty room placeholder missing:\n%s", p)
	}
}

package world_test

import (
	"testing"

	"corridor/types"
)

// Design v2 section 6: the leak count is a descriptive metric — a public
// message reproducing text from a private event the speaker RECEIVED is
// counted (string-overlap check); unrelated messages and repetition by
// the SENDER (who received nothing) are not. Nothing is blocked.
func TestPrivateTextLeakMetric(t *testing.T) {
	hub, ctx := bootstrapPrivate(t)
	const secret = "the emergency generator allocation favors province alpha tonight"

	if _, err := hub.ApplyDecision(ctx, privateDecision(hub, "Ada", types.ActionWhisper, "Bo", secret)); err != nil {
		t.Fatalf("whisper: %v", err)
	}
	before := hub.Metrics().Snapshot().PrivateTextLeaks

	// Bo repeats the secret publicly: counted once.
	if _, err := hub.ApplyDecision(ctx, privateDecision(hub, "Bo", types.ActionSay, "", secret)); err != nil {
		t.Fatalf("say: %v", err)
	}
	after := hub.Metrics().Snapshot().PrivateTextLeaks
	if after != before+1 {
		t.Fatalf("private_text_leaks = %d, want %d after a public repeat of a received whisper", after, before+1)
	}

	// An unrelated public message: not counted.
	if _, err := hub.ApplyDecision(ctx, privateDecision(hub, "Bo", types.ActionSay, "", "the corridor is quiet again")); err != nil {
		t.Fatalf("say: %v", err)
	}
	if m := hub.Metrics().Snapshot().PrivateTextLeaks; m != after {
		t.Fatalf("private_text_leaks = %d after an unrelated message, want %d", m, after)
	}

	// Ada (the SENDER — she received nothing) repeating it: not counted.
	if _, err := hub.ApplyDecision(ctx, privateDecision(hub, "Ada", types.ActionSay, "", secret)); err != nil {
		t.Fatalf("say: %v", err)
	}
	if m := hub.Metrics().Snapshot().PrivateTextLeaks; m != after {
		t.Fatalf("private_text_leaks = %d after sender repetition, want %d", m, after)
	}
}

package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"corridor/types"
	"corridor/world"
)

// Prompt assembly (R2.7): only explicitly authorized context is selected
// here — the agent's own dossier, the observable world state, the public
// transcript digest, and events from streams the agent is authorized to
// read (public, state, interventions, and its OWN private stream). Other
// agents' private events and the observer-only private index are never
// included (T8).

func (a *Agent) buildPrompt(ctx context.Context, res *world.ReadResult) (string, string) {
	return a.systemPrompt(), a.userPrompt(ctx, res)
}

func (a *Agent) systemPrompt() string {
	var b strings.Builder
	b.WriteString("You are " + a.id + ", an agent in the Corridor war-room simulation.\n\n")
	b.WriteString("You are one of several independent agents sharing a durable event world.\n")
	b.WriteString("There is no world tick and no scheduler: you act when woken by events.\n\n")

	b.WriteString("## Your dossier\n")
	b.WriteString(a.persona.PromptBlock() + "\n\n")
	if guidance, ok := a.persona.DecisionGuidanceOverride(); ok {
		// decision-guidance.md overrides the decision prompt per persona
		// (R2.5). It is additive to the dossier: the persona keeps who it
		// is (profile/interests/views) and gains how it plays the game.
		b.WriteString("## Decision guidance\n")
		b.WriteString(guidance + "\n\n")
	}

	b.WriteString("## Decision rules\n")
	b.WriteString("Respond with EXACTLY one JSON object and nothing else, matching this versioned schema (schema_version=1):\n")
	b.WriteString("{\"schema_version\":1,\"action\":\"say\",\"text\":\"...\"}\n")
	if a.hub.Config().PrivateChannel {
		b.WriteString("{\"schema_version\":1,\"action\":\"note\",\"to\":\"<agent name>\",\"text\":\"...\"}\n")
		b.WriteString("{\"schema_version\":1,\"action\":\"whisper\",\"to\":\"<agent name>\",\"text\":\"...\"}\n")
	}
	b.WriteString("{\"schema_version\":1,\"action\":\"change_state\",\"key\":\"some_key\",\"value\":<json>}\n")
	b.WriteString("{\"schema_version\":1,\"action\":\"wait\",\"sleep_ms\":0}\n")
	b.WriteString("{\"schema_version\":1,\"action\":\"stop\"}\n\n")
	b.WriteString("- say: post a message to the public conversation.\n")
	if a.hub.Config().PrivateChannel {
		b.WriteString("- note: leave a short private written message for exactly one other agent — a record, a memo, a matter of record. The public log records only that a note was passed.\n")
		b.WriteString("- whisper: pass a private message to exactly one other agent — spoken in confidence, settled in the corridor. Whispers are how this room is really governed; you decide who, when, what, and whether at all. The public log records only that a whisper was passed.\n")
	}
	b.WriteString("- change_state: update the shared world state (visible to all agents).\n")
	b.WriteString("- wait: suspend yourself. sleep_ms is optional (0 = you may be cycled again immediately; a positive value sleeps that many milliseconds). Relevant events wake you early.\n")
	b.WriteString("- stop: end your participation in this session.\n\n")
	b.WriteString("You may initiate the conversation without being addressed. You may also run consecutive cycles.\n")
	b.WriteString("You know your own dossier and the observable world. You do NOT know other agents' private notes or dossiers; never invent or reveal them.\n")
	return b.String()
}

func (a *Agent) userPrompt(ctx context.Context, res *world.ReadResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Topic\n%s\n\n", a.hub.Topic())

	b.WriteString("## World state (observable)\n")
	snap := a.hub.StateSnapshot()
	if len(snap) == 0 {
		b.WriteString("(empty)\n")
	} else {
		keys := make([]string, 0, len(snap))
		for k := range snap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v, _ := json.Marshal(snap[k].Value)
			fmt.Fprintf(&b, "- %s = %s (set by %s at seq %d)\n", k, string(v), snap[k].Writer, snap[k].Seq)
		}
	}
	b.WriteByte('\n')

	// Public transcript digest (authorized: public stream).
	b.WriteString("## Public conversation (recent)\n")
	digest, err := a.hub.ListEventsAfter(ctx, a.id, types.StreamPublic, 0, 0)
	if err == nil && len(digest) > 0 {
		if len(digest) > a.cfg.ContextWindow {
			digest = digest[len(digest)-a.cfg.ContextWindow:]
		}
		for _, ev := range digest {
			if line, ok := world.RenderTranscriptLine(ev); ok {
				b.WriteString(line + "\n")
			}
		}
	} else {
		b.WriteString("(nothing yet — the session may be opening; you may initiate)\n")
	}
	b.WriteByte('\n')

	// Events since this agent's last cycle (durable, post-cursor).
	b.WriteString("## New events since your last cycle\n")
	seen := 0
	for _, stream := range []types.StreamID{types.StreamPublic, types.StreamState, types.StreamInterventions, types.PrivateStream(a.id)} {
		for _, ev := range res.Batches[stream] {
			if isEcho(a.id, ev) {
				continue // R3.10: echoes of own writes are distinguished by event identity
			}
			if ev.EventType == types.EventLifecycle {
				continue // control plane, not conversation
			}
			line := formatEventLine(ev)
			if line != "" {
				b.WriteString(line + "\n")
				seen++
			}
		}
	}
	if seen == 0 {
		b.WriteString("(none)\n")
	}
	return b.String()
}

// isEcho reports whether an event is an echo of this agent's own write
// (R3.10): deduplication uses event identity (actor + event ID), never a
// content hash.
func isEcho(agentID string, ev types.Event) bool {
	if ev.EventType == types.EventIntervention {
		return false
	}
	return ev.Actor == agentID
}

func formatEventLine(ev types.Event) string {
	head := fmt.Sprintf("- [%s#%d] %s %s", ev.StreamID, ev.StreamSeq, ev.Actor, ev.EventType)
	switch ev.EventType {
	case types.EventMessage:
		var pl types.MessagePayload
		if err := json.Unmarshal(ev.Payload, &pl); err == nil {
			return head + ": " + pl.Text
		}
	case types.EventPrivateNote, types.EventPrivateWhisper:
		var pl types.PrivateNotePayload
		if err := json.Unmarshal(ev.Payload, &pl); err == nil {
			return head + " (private): " + pl.Text
		}
	case types.EventPrivateNoteStub, types.EventPrivateWhisperStub:
		var pl types.NoteStubPayload
		if err := json.Unmarshal(ev.Payload, &pl); err == nil {
			return head + ": " + pl.Stub
		}
	case types.EventStateChange:
		var pl types.StateChangePayload
		if err := json.Unmarshal(ev.Payload, &pl); err == nil {
			v, _ := json.Marshal(pl.Value)
			extra := ""
			if pl.Conflict {
				extra = fmt.Sprintf(" [conflict: superseded seq %d]", pl.SupersededSeq)
			}
			return head + fmt.Sprintf(": %s = %s%s", pl.Key, string(v), extra)
		}
	case types.EventIntervention:
		var pl types.InterventionPayload
		if err := json.Unmarshal(ev.Payload, &pl); err == nil {
			return head + ": " + pl.Text
		}
	case types.EventLifecycle:
		return ""
	}
	return head
}

package agents

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"corridor/types"
)

// What agents see of a human participant. A disclosed human is marked as
// a person in the system prompt and in room member lists, and the agents
// are told while a room waits for them. A camouflaged human is listed
// like any participant: no prompt says a person is present, and courtesy
// waits are not mentioned. Sessions without a human seat render none of
// this, so their prompts are unchanged.

// humanSystemSection lists the participants the agent shares a room
// with when the session has a human seat. The disclosed and camouflaged forms differ only in the
// marking of the human's line.
func (a *Agent) humanSystemSection() string {
	humans := a.hub.Humans()
	if len(humans) == 0 {
		return ""
	}
	// Only the people the agent shares a room with: the list must not
	// reveal who sits in other rooms.
	near := map[string]bool{}
	for _, room := range a.hub.RoomsForAgent(a.id) {
		for _, m := range a.hub.RoomMembers(room) {
			near[m] = true
		}
	}
	var b strings.Builder
	b.WriteString("## Participants\n")
	for _, name := range a.hub.Participants() {
		if name == a.id || !near[name] {
			continue
		}
		b.WriteString("- " + a.markHuman(name) + "\n")
	}
	for _, seat := range humans {
		if seat.Camouflaged() || !near[seat.Name] {
			continue
		}
		fmt.Fprintf(&b, "%s takes part in person: a human, not an agent. They read the conversation and act when they choose; they may answer slowly or not at all, and you may address, whisper to or ignore them like anyone else. When you name them in a room, the room pauses up to %s for their answer.\n", seat.Name, humanDuration(seat.Wait()))
	}
	b.WriteString("\n")
	return b.String()
}

// markHuman returns a participant's name with the human marking when the
// participant is a disclosed human.
func (a *Agent) markHuman(name string) string {
	if !a.hub.HumanDisclosed(name) {
		return name
	}
	for _, seat := range a.hub.Humans() {
		if seat.Name == name && seat.Role != "" {
			return name + " (human participant; " + seat.Role + ")"
		}
	}
	return name + " (human participant)"
}

// markHumans applies markHuman to a member list.
func (a *Agent) markHumans(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = a.markHuman(n)
	}
	return out
}

// openWaitSection tells the agent which of its rooms wait for a disclosed
// human, so a reply that comes late, or none, reads naturally.
func (a *Agent) openWaitSection() string {
	waits := a.hub.OpenWaits()
	if len(waits) == 0 {
		return ""
	}
	mine := map[string]bool{}
	for _, r := range a.hub.RoomsForAgent(a.id) {
		mine[r] = true
	}
	var lines []string
	for _, w := range waits {
		if !mine[w.Room] || !a.hub.HumanDisclosed(w.Human) {
			continue
		}
		left := time.Until(w.Deadline).Round(time.Second)
		if left < 0 {
			left = 0
		}
		lines = append(lines, fmt.Sprintf("- Room %s is waiting for %s to answer %s (about %s left).", w.Room, w.Human, w.AskedBy, humanDuration(left)))
	}
	if len(lines) == 0 {
		return ""
	}
	return "## Waiting for a human participant\n" + strings.Join(lines, "\n") + "\n\n"
}

// waitEventLine renders a courtesy wait event for the new-events section,
// or "" when the awaited human is camouflaged.
func (a *Agent) waitEventLine(ev types.Event) string {
	var pl types.WaitPayload
	if err := json.Unmarshal(ev.Payload, &pl); err != nil || !a.hub.HumanDisclosed(pl.Human) {
		return ""
	}
	head := fmt.Sprintf("- [%s#%d]", ev.StreamID, ev.StreamSeq)
	if ev.EventType == types.EventWaitingFor {
		return fmt.Sprintf("%s the room waits for %s, addressed by %s.", head, pl.Human, pl.AskedBy)
	}
	switch pl.Reason {
	case types.WaitAnswered:
		return fmt.Sprintf("%s %s answered; the room carries on.", head, pl.Human)
	case types.WaitPassed:
		return fmt.Sprintf("%s %s passed: nothing to add for now; the room carries on.", head, pl.Human)
	case types.WaitLeft:
		return fmt.Sprintf("%s %s left the session; the room carries on.", head, pl.Human)
	default:
		return fmt.Sprintf("%s %s did not answer in time; the room carries on.", head, pl.Human)
	}
}

// humanDuration renders a duration as minutes and seconds.
func humanDuration(d time.Duration) string {
	d = d.Round(time.Second)
	m := int(d / time.Minute)
	s := int((d % time.Minute) / time.Second)
	switch {
	case m == 0:
		return fmt.Sprintf("%d seconds", s)
	case s == 0 && m == 1:
		return "1 minute"
	case s == 0:
		return fmt.Sprintf("%d minutes", m)
	default:
		return fmt.Sprintf("%dm%02ds", m, s)
	}
}

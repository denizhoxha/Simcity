package agents

import (
	"encoding/json"
	"strings"
	"testing"

	"corridor/types"
)

func budgetCfg() types.PromptBudgetConfig {
	return DefaultPromptBudget()
}

func msgCandidate(seq int64, stream types.StreamID, actor, text string) retrievalCandidate {
	pl, _ := json.Marshal(types.MessagePayload{Text: text})
	return retrievalCandidate{
		Event: types.Event{
			EventID: "evt_cand_" + text, StreamID: stream, StreamSeq: seq,
			EventType: types.EventMessage, Actor: actor, Payload: pl,
		},
		Line: "- [" + string(stream) + "#" + itoa(seq) + "] " + actor + " message: " + text,
	}
}

// privCandidate is one private-stream candidate (received note) rendered
// the way the private exchanges section renders it.
func privCandidate(seq int64, stream types.StreamID, actor, text string) retrievalCandidate {
	pl, _ := json.Marshal(types.PrivateNotePayload{Text: text})
	return retrievalCandidate{
		Event: types.Event{
			EventID: "evt_cand_" + text, StreamID: stream, StreamSeq: seq,
			EventType: types.EventPrivateNote, Actor: actor, Payload: pl,
		},
		Line: "- [" + string(stream) + "#" + itoa(seq) + "] " + actor + " noted to you: " + text,
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// An old but relevant private event is selected over recent irrelevant
// private ones when the section budget forces a choice; with relevance
// and salience weights zeroed, recency-only selection picks the recent
// ones instead (the baseline the design replaces).
func TestSelectionRelevantBeatsRecentIrrelevant(t *testing.T) {
	agent := "Bo"
	trig := privCandidate(1, types.StreamPublic, "Ada", "the generators plan for the blackout")
	trigSet := triggerTermSet(agent, []types.Event{trig.Event})

	// All candidates live in the agent's own private stream (one section,
	// one seq space — as the real private exchanges section is).
	var cands []retrievalCandidate
	cands = append(cands, privCandidate(1, types.PrivateStream(agent), "Ada", "remember the generators plan for the blackout cabinet"))
	for i := 2; i <= 12; i++ {
		cands = append(cands, privCandidate(int64(i), types.PrivateStream(agent), "Cy", "lunch discussion number "+itoa(int64(i))))
	}
	// Budget fits roughly three lines: the old relevant one plus two
	// recent ones under weighted scoring.
	budget := EstimateTokens(cands[0].Line) + 2*EstimateTokens(cands[1].Line)

	pb := budgetCfg()
	selected := selectWithinBudget(agent, pb, cands, trigSet, budget)
	if len(selected) == 0 {
		t.Fatal("nothing selected")
	}
	found := false
	for _, ev := range selected {
		if strings.HasPrefix(ev.EventID, "evt_cand_remember") {
			found = true
		}
	}
	if !found {
		t.Fatalf("old relevant private event not selected: %+v", selected)
	}

	// Recency-only baseline (weights zeroed except recency) drops it.
	pbPlain := pb
	pbPlain.WRelevance = 0
	pbPlain.WSalience = 0
	selectedPlain := selectWithinBudget(agent, pbPlain, cands, trigSet, budget)
	for _, ev := range selectedPlain {
		if strings.HasPrefix(ev.EventID, "evt_cand_remember") {
			t.Fatal("recency-only selection kept the old event — test no longer distinguishes the modes")
		}
	}
}

// Selection is deterministic: the same event log and trigger yield the
// identical selection on repeated runs.
func TestSelectionDeterministic(t *testing.T) {
	pb := budgetCfg()
	trig := msgCandidate(1, types.StreamPublic, "Ada", "generators and hospitals")
	trigSet := triggerTermSet("Bo", []types.Event{trig.Event})
	var cands []retrievalCandidate
	cands = append(cands, msgCandidate(1, types.StreamPublic, "Ada", "generators for hospitals"))
	for i := 2; i <= 30; i++ {
		cands = append(cands, msgCandidate(int64(i), types.StreamPublic, "Cy", "chat about weather "+itoa(int64(i))))
	}
	first := selectWithinBudget("Bo", pb, cands, trigSet, 200)
	for run := 0; run < 5; run++ {
		again := selectWithinBudget("Bo", pb, cands, trigSet, 200)
		if len(first) != len(again) {
			t.Fatalf("run %d: %d vs %d selected", run, len(first), len(again))
		}
		for i := range first {
			if first[i].EventID != again[i].EventID || first[i].StreamSeq != again[i].StreamSeq {
				t.Fatalf("run %d: selection differs at %d", run, i)
			}
		}
	}
	// Selected events are rendered in sequence order (their input order).
	for i := 1; i < len(first); i++ {
		if first[i].StreamSeq < first[i-1].StreamSeq {
			t.Fatal("selection not in sequence order")
		}
	}
}

// The budget is respected: estimated tokens of selected lines never
// exceed the budget, and candidates that individually do not fit are
// skipped rather than truncating the prompt.
func TestSelectionRespectsBudget(t *testing.T) {
	pb := budgetCfg()
	var cands []retrievalCandidate
	for i := 1; i <= 20; i++ {
		cands = append(cands, msgCandidate(int64(i), types.StreamPublic, "Ada", strings.Repeat("word ", 20)+itoa(int64(i))))
	}
	for _, budget := range []int{50, 120, 300} {
		selected := selectWithinBudget("Bo", pb, cands, nil, budget)
		lines := map[string]string{}
		for _, c := range cands {
			lines[c.Event.EventID] = c.Line
		}
		tokens := 0
		for _, ev := range selected {
			tokens += EstimateTokens(lines[ev.EventID])
		}
		if tokens > budget {
			t.Fatalf("budget %d exceeded: %d", budget, tokens)
		}
	}
}

// Selection never produces an event the caller did not pass in: no
// unauthorized event can ever be a candidate (R2.7 by construction).
func TestSelectionOnlyFromGivenCandidates(t *testing.T) {
	pb := budgetCfg()
	cands := []retrievalCandidate{
		msgCandidate(1, types.StreamPublic, "Ada", "alpha"),
		msgCandidate(2, types.StreamPublic, "Bo", "beta"),
		msgCandidate(3, types.StreamPublic, "Cy", "gamma"),
	}
	selected := selectWithinBudget("Bo", pb, cands, nil, 12)
	allowed := map[string]bool{}
	for _, c := range cands {
		allowed[c.Event.EventID] = true
	}
	for _, ev := range selected {
		if !allowed[ev.EventID] {
			t.Fatalf("selected event %q was not a candidate", ev.EventID)
		}
	}
}

// Salience awards the addressed point for public messages that mention
// the agent by a single name token (issue #7): the old full-name
// strings.Contains rule never fired on live dialogue.
func TestSalienceAddressedByNameToken(t *testing.T) {
	ev := func(text string) types.Event {
		pl, _ := json.Marshal(types.MessagePayload{Text: text})
		return types.Event{
			EventID: "evt_sal_" + text, StreamID: types.StreamPublic, StreamSeq: 1,
			EventType: types.EventMessage, Actor: "Ada", Payload: pl,
		}
	}
	addressed := salienceScore("Andreas Babler", ev("Andreas — the grid is failing"))
	if addressed <= 0 {
		t.Fatalf("first-name address scored %v, want the addressed salience point", addressed)
	}
	possessive := salienceScore("Andreas Babler", ev("Babler's own office said so"))
	if possessive <= 0 {
		t.Fatalf("possessive address scored %v, want the addressed salience point", possessive)
	}
	unaddressed := salienceScore("Andreas Babler", ev("the grid is failing"))
	if unaddressed != 0 {
		t.Fatalf("unaddressed message scored %v, want the addressed point absent", unaddressed)
	}
	if addressed != possessive {
		t.Fatalf("possessive score %v != plain address %v", possessive, addressed)
	}
}

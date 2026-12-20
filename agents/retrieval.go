package agents

import (
	"encoding/json"
	"math"
	"sort"
	"strings"

	"corridor/types"
	"corridor/world"
)

// Deterministic retrieval (design v2 M1): when a section's candidates
// exceed its token budget, selection — not blind recency truncation —
// decides what is shown. score = w_recency·recency + w_relevance·
// relevance + w_salience·salience, with weights from the session config.
// Everything here is stdlib and in-process (owner decision 4): no model
// call, so the selection is identical for a given event log and testable
// with fixed fixtures. Candidates are ALWAYS built from events the agent
// is authorized to read (R2.7): the caller passes only its own streams.

// retrievalCandidate is one event plus its rendered prompt line; the
// token estimate is taken from the line, because that is what enters the
// prompt.
type retrievalCandidate struct {
	Event types.Event
	Line  string
}

// PublicCandidates renders public-stream events the way the prompt does.
func PublicCandidates(events []types.Event) []retrievalCandidate {
	var out []retrievalCandidate
	for _, ev := range events {
		line, ok := world.RenderTranscriptLine(ev)
		if !ok {
			line = formatEventLine(ev)
		}
		out = append(out, retrievalCandidate{Event: ev, Line: line})
	}
	return out
}

// PrivateCandidates renders the agent's own received/sent private events
// the way the private exchanges section does.
func PrivateCandidates(recv, sent []types.Event) []retrievalCandidate {
	var out []retrievalCandidate
	for _, ev := range append(append([]types.Event{}, recv...), sent...) {
		line, ok := privateExchangeLine(ev)
		if !ok {
			continue
		}
		out = append(out, retrievalCandidate{Event: ev, Line: line})
	}
	return out
}

// privateExchangeLine renders one received or sent private message.
func privateExchangeLine(ev types.Event) (string, bool) {
	switch ev.EventType {
	case types.EventPrivateNote, types.EventPrivateWhisper:
		var pl types.PrivateNotePayload
		if err := json.Unmarshal(ev.Payload, &pl); err != nil {
			return "", false
		}
		verb := "noted"
		if ev.EventType == types.EventPrivateWhisper {
			verb = "whispered"
		}
		return formatPrivateRecvLine(ev.StreamID, ev.StreamSeq, ev.Actor, verb, pl.Text), true
	case types.EventPrivateNoteSent, types.EventPrivateWhisperSent:
		var pl types.PrivateSentPayload
		if err := json.Unmarshal(ev.Payload, &pl); err != nil {
			return "", false
		}
		verb := "noted"
		if ev.EventType == types.EventPrivateWhisperSent {
			verb = "whispered"
		}
		return formatPrivateSentLine(ev.StreamID, ev.StreamSeq, verb, pl.To, pl.Text), true
	}
	return "", false
}

func formatPrivateRecvLine(stream types.StreamID, seq int64, actor, verb, text string) string {
	return "- [" + string(stream) + "#" + itoa64(seq) + "] " + actor + " " + verb + " to you: " + text
}

func formatPrivateSentLine(stream types.StreamID, seq int64, verb, to, text string) string {
	return "- [" + string(stream) + "#" + itoa64(seq) + "] You " + verb + " to " + to + ": " + text
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

// tokenize splits text into lowercase alphanumeric terms. No stopword
// filtering: the rule is simple, deterministic and good enough for
// keyword overlap at this scale.
func tokenize(s string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, f := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	}) {
		out[f] = struct{}{}
	}
	return out
}

// eventTerms is the keyword term set of an event: agent names (actor,
// recipient), content terms of its payload, and state keys.
func eventTerms(ev types.Event) map[string]struct{} {
	terms := map[string]struct{}{}
	add := tokenize(ev.Actor)
	for k := range add {
		terms[k] = struct{}{}
	}
	if ev.Recipient != nil {
		for k := range tokenize(*ev.Recipient) {
			terms[k] = struct{}{}
		}
	}
	switch ev.EventType {
	case types.EventMessage:
		if pl, err := types.DecodeMessage(ev.Payload); err == nil {
			for k := range tokenize(pl.Text) {
				terms[k] = struct{}{}
			}
		}
	case types.EventPrivateNote, types.EventPrivateWhisper:
		if pl, err := types.DecodePrivateNote(ev.Payload); err == nil {
			for k := range tokenize(pl.Text) {
				terms[k] = struct{}{}
			}
		}
	case types.EventPrivateNoteSent, types.EventPrivateWhisperSent:
		if pl, err := types.DecodePrivateSent(ev.Payload); err == nil {
			for k := range tokenize(pl.Text) {
				terms[k] = struct{}{}
			}
		}
	case types.EventPrivateNoteStub, types.EventPrivateWhisperStub:
		if pl, err := types.DecodeNoteStub(ev.Payload); err == nil {
			for k := range tokenize(pl.To + " " + pl.Stub) {
				terms[k] = struct{}{}
			}
		}
	case types.EventStateChange:
		if pl, err := types.DecodeStateChange(ev.Payload); err == nil {
			for k := range tokenize(pl.Key) {
				terms[k] = struct{}{}
			}
		}
	case types.EventIntervention:
		if pl, err := types.DecodeIntervention(ev.Payload); err == nil {
			for k := range tokenize(pl.Source + " " + pl.Text) {
				terms[k] = struct{}{}
			}
		}
	}
	return terms
}

// TriggerTermSet builds the relevance query from the cycle's trigger
// events plus the agent names and the observable state keys: the terms
// the current moment is "about" (design v2 M1).
func TriggerTermSet(agent string, agents []string, stateKeys []string, triggers []types.Event) map[string]struct{} {
	terms := map[string]struct{}{}
	for _, a := range agents {
		for k := range tokenize(a) {
			terms[k] = struct{}{}
		}
	}
	for _, k := range stateKeys {
		for t := range tokenize(k) {
			terms[t] = struct{}{}
		}
	}
	for _, ev := range triggers {
		for t := range eventTerms(ev) {
			terms[t] = struct{}{}
		}
	}
	return terms
}

// triggerTermSet is the single-agent convenience wrapper used by tests
// and simple callers.
func triggerTermSet(agent string, triggers []types.Event) map[string]struct{} {
	return TriggerTermSet(agent, []string{agent}, nil, triggers)
}

// salience is rule-based, never model-rated (design v2 M1): addressed to
// this agent by name, private, a state change, an intervention, or a
// conflict/supersession. Normalized to [0,1].
func salienceScore(agent string, ev types.Event) float64 {
	s := 0.0
	if types.IsPrivate(ev.StreamID) || types.IsPrivateSent(ev.StreamID) {
		s++
	}
	switch ev.EventType {
	case types.EventMessage:
		// Shared name matching (issue #7): the full name OR any name token
		// standing as a word, with apostrophes and other punctuation as
		// boundaries. The full name rarely appears in live dialogue, so the
		// old strings.Contains(fullName) rule never awarded this point.
		if pl, err := types.DecodeMessage(ev.Payload); err == nil && namesAgent(pl.Text, agent) {
			s++
		}
	case types.EventPrivateNoteStub, types.EventPrivateWhisperStub:
		if pl, err := types.DecodeNoteStub(ev.Payload); err == nil && pl.To == agent {
			s++
		}
	case types.EventStateChange:
		s++
		if pl, err := types.DecodeStateChange(ev.Payload); err == nil && pl.Conflict {
			s++
		}
	case types.EventIntervention:
		s++
	}
	if s > 3 {
		s = 3
	}
	return s / 3.0
}

// recencyScore decays by SEQUENCE distance within the candidate stream —
// never wall-clock, so the score is replay-stable (design v2 M1).
func recencyScore(seq, maxSeq int64, tau int) float64 {
	if tau <= 0 {
		tau = 20
	}
	d := maxSeq - seq
	if d < 0 {
		d = 0
	}
	return float64(tau) / (float64(tau) + float64(d))
}

// relevanceScore is the binary-cosine keyword overlap between the
// candidate's terms and the trigger terms.
func relevanceScore(candTerms, trigTerms map[string]struct{}) float64 {
	if len(candTerms) == 0 || len(trigTerms) == 0 {
		return 0
	}
	inter := 0
	for t := range candTerms {
		if _, ok := trigTerms[t]; ok {
			inter++
		}
	}
	return float64(inter) / math.Sqrt(float64(len(candTerms))*float64(len(trigTerms)))
}

// selectWithinBudget returns the candidates whose total estimated tokens
// fit budgetTokens, chosen by score (deterministic: ties break on stream
// ID then sequence). If everything fits, everything is returned in
// sequence order; otherwise the highest-scoring events that fit are
// selected and returned in sequence order. A candidate that individually
// exceeds the budget is skipped, never truncated. budgetTokens <= 0
// selects nothing.
func selectWithinBudget(agent string, pb types.PromptBudgetConfig, cands []retrievalCandidate, trigTerms map[string]struct{}, budgetTokens int) []types.Event {
	selected, _, _ := selectDetailed(agent, pb, cands, trigTerms, budgetTokens)
	return selected
}

// selectDetailed is selectWithinBudget plus the pieces the excerpt
// fallback needs (issue #2): the candidates in SELECTION (score) order
// and the tokens the full-text selection consumed. Selection itself is
// unchanged: skip-don't-truncate over score-ordered candidates, ties
// broken by stream then sequence (deterministic).
func selectDetailed(agent string, pb types.PromptBudgetConfig, cands []retrievalCandidate, trigTerms map[string]struct{}, budgetTokens int) (selected []types.Event, ranked []retrievalCandidate, used int) {
	if len(cands) == 0 {
		return nil, nil, 0
	}
	if budgetTokens <= 0 {
		return nil, append([]retrievalCandidate{}, cands...), 0
	}
	total := 0
	for _, c := range cands {
		total += EstimateTokens(c.Line)
	}
	if total <= budgetTokens {
		out := make([]types.Event, 0, len(cands))
		for _, c := range cands {
			out = append(out, c.Event)
		}
		return out, append([]retrievalCandidate{}, cands...), total
	}
	ranking := rankCandidates(agent, pb, cands, trigTerms)
	picked := map[int]bool{}
	used = 0
	for _, r := range ranking {
		toks := EstimateTokens(cands[r.idx].Line)
		if used+toks > budgetTokens {
			continue // skip, do not truncate
		}
		used += toks
		picked[r.idx] = true
	}
	ranked = make([]retrievalCandidate, 0, len(cands))
	for _, r := range ranking {
		ranked = append(ranked, cands[r.idx])
	}
	selected = make([]types.Event, 0, len(picked))
	for i, c := range cands { // sequence order
		if picked[i] {
			selected = append(selected, c.Event)
		}
	}
	return selected, ranked, used
}

// rankedCandidate is one candidate with its retrieval score.
type rankedCandidate struct {
	idx   int
	score float64
}

// rankCandidates scores every candidate and returns them in selection
// order: score descending, ties broken by stream ID then sequence
// (deterministic).
func rankCandidates(agent string, pb types.PromptBudgetConfig, cands []retrievalCandidate, trigTerms map[string]struct{}) []rankedCandidate {
	maxSeq := map[types.StreamID]int64{}
	for _, c := range cands {
		if c.Event.StreamSeq > maxSeq[c.Event.StreamID] {
			maxSeq[c.Event.StreamID] = c.Event.StreamSeq
		}
	}
	ranking := make([]rankedCandidate, 0, len(cands))
	for i, c := range cands {
		s := pb.WRecency*recencyScore(c.Event.StreamSeq, maxSeq[c.Event.StreamID], pb.RecencyTau) +
			pb.WRelevance*relevanceScore(eventTerms(c.Event), trigTerms) +
			pb.WSalience*salienceScore(agent, c.Event)
		ranking = append(ranking, rankedCandidate{idx: i, score: s})
	}
	sort.SliceStable(ranking, func(i, j int) bool {
		if ranking[i].score != ranking[j].score {
			return ranking[i].score > ranking[j].score
		}
		a, b := cands[ranking[i].idx].Event, cands[ranking[j].idx].Event
		if a.StreamID != b.StreamID {
			return a.StreamID < b.StreamID
		}
		return a.StreamSeq < b.StreamSeq
	})
	return ranking
}

// coveragePlan is what one selection section renders (gap 3):
// coverage FIRST — every must-cover candidate gets a line (excerpt unless
// it is upgraded to full text), then depth follows with the rest of the
// budget. Maps are keyed by event ID; the token counts are what the
// rendered lines consume.
type coveragePlan struct {
	full        map[string]bool
	excerpt     map[string]bool
	excerptToks map[string]int
	fullToks    int
	excerptUsed int
	// ranking holds the candidates in selection (score) order — the tail
	// offer (gap 2) walks it, never the sequence order.
	ranking []retrievalCandidate
}

// planSelection plans one section's rendering, coverage before depth
// (gap 3), within budget tokens:
//
//   - If everything fits, everything renders as full text (unchanged).
//   - Step A: every must-cover candidate gets a marked excerpt line,
//     best score first, within the budget. When the must-cover excerpts
//     alone exceed the budget they are taken by score and the rest are
//     left out (counted as missing).
//   - Step B: with the rest of the budget, candidates are upgraded from
//     excerpt to full text by score, and other candidates are added as
//     full text — the same score-ordered skip-don't-truncate greedy the
//     selection has always used. An upgraded candidate is rendered once,
//     as full text.
//   - Step C: leftover goes to excerpts of the other candidates.
//
// mustCover reports which candidates may not silently vanish: the agent's
// own private messages (all of them) and the public messages that address
// the agent by name. Deterministic for the same inputs.
func planSelection(agent string, pb types.PromptBudgetConfig, cands []retrievalCandidate, trigTerms map[string]struct{}, budget int, mustCover func(types.Event) bool) coveragePlan {
	plan := coveragePlan{full: map[string]bool{}, excerpt: map[string]bool{}, excerptToks: map[string]int{}}
	if len(cands) == 0 || budget <= 0 {
		return plan
	}
	total := 0
	for _, c := range cands {
		total += EstimateTokens(c.Line)
	}
	if total <= budget {
		for _, c := range cands {
			plan.full[c.Event.EventID] = true
			plan.fullToks += EstimateTokens(c.Line)
		}
		plan.ranking = append([]retrievalCandidate{}, cands...)
		return plan
	}
	ranking := rankCandidates(agent, pb, cands, trigTerms)
	plan.ranking = make([]retrievalCandidate, 0, len(cands))
	for _, r := range ranking {
		plan.ranking = append(plan.ranking, cands[r.idx])
	}
	excerptToksOf := func(c retrievalCandidate) (int, bool) {
		line, ok := excerptLine(c.Event)
		if !ok {
			return 0, false
		}
		labelled := labelLine(types.OriginWitnessed, line)
		return EstimateTokens(labelled), true
	}
	usedExcerpt, usedFull := 0, 0
	// Step A: must-cover excerpts, best score first.
	for _, r := range ranking {
		c := cands[r.idx]
		if plan.excerpt[c.Event.EventID] || !mustCover(c.Event) {
			continue
		}
		toks, ok := excerptToksOf(c)
		if !ok || usedExcerpt+usedFull+toks > budget {
			continue // does not fit: the candidate stays missing (counted)
		}
		plan.excerpt[c.Event.EventID] = true
		plan.excerptToks[c.Event.EventID] = toks
		usedExcerpt += toks
	}
	// Step B: full text, score order, skip-don't-truncate; an upgraded
	// candidate releases its excerpt line (rendered once, as full text).
	for _, r := range ranking {
		c := cands[r.idx]
		if plan.full[c.Event.EventID] {
			continue
		}
		ft := EstimateTokens(labelLine(types.OriginWitnessed, c.Line))
		free := budget - usedExcerpt + plan.excerptToks[c.Event.EventID]
		if usedFull+ft > free {
			continue
		}
		if plan.excerpt[c.Event.EventID] {
			usedExcerpt -= plan.excerptToks[c.Event.EventID]
			delete(plan.excerpt, c.Event.EventID)
			delete(plan.excerptToks, c.Event.EventID)
		}
		plan.full[c.Event.EventID] = true
		usedFull += ft
	}
	plan.fullToks = usedFull
	// Step C: leftover goes to excerpts of the other candidates.
	for _, r := range ranking {
		c := cands[r.idx]
		if plan.full[c.Event.EventID] || plan.excerpt[c.Event.EventID] || mustCover(c.Event) {
			continue
		}
		toks, ok := excerptToksOf(c)
		if !ok || usedExcerpt+usedFull+toks > budget {
			continue
		}
		plan.excerpt[c.Event.EventID] = true
		plan.excerptToks[c.Event.EventID] = toks
		usedExcerpt += toks
	}
	plan.excerptUsed = usedExcerpt
	return plan
}

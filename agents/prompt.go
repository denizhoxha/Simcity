package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"corridor/types"
	"corridor/world"
)

// Prompt assembly (R2.7): only explicitly authorized context is selected
// here — the agent's own dossier, the observable world state, the public
// transcript digest, and events from streams the agent is authorized to
// read (public, state, interventions, and its OWN private and private-sent
// streams). Other agents' private events and the observer-only private
// index are never included (T8).
//
// Budget shares (design v2 section 5, owner decision 7): persona, rules,
// world state and "new events since your last cycle" are never truncated
// (the new-events section falls back to M1 selection only if it alone
// exceeds the window). The remainder is split into fixed shares for
// private exchanges, the public conversation, consolidated notes and
// carryover; when a section's candidates exceed its share, M1 selection
// decides what fits — deterministically, by score.

func (a *Agent) buildPrompt(ctx context.Context, res *world.ReadResult, stats *PromptStats) (string, string) {
	sys := a.systemPrompt()
	return sys, a.userPrompt(ctx, res, EstimateTokens(sys), stats)
}

func (a *Agent) systemPrompt() string {
	var b strings.Builder
	b.WriteString("You are " + a.id + ", an agent in the Corridor simulation.\n\n")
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
	b.WriteString("Keep your messages short so they fit everyone's context: aim for public messages under about 120 words and private messages under about 80.\n")
	b.WriteString("You know your own dossier and the observable world. You do NOT know other agents' private notes or dossiers; never invent or reveal them.\n")
	b.WriteString("\n")
	b.WriteString("Prompt items carry an origin label. [witnessed]: a raw event you were authorized to see — it records that something was said, NOT that it is true. [ratified]: the room's recorded state; only change_state alters it. [inferred]: your own model-produced notes — they may be wrong.\n")
	return b.String()
}

// labelLine stamps an origin label (design v2 M3) onto a rendered prompt
// line: "- [witnessed] ...". Labels are a prompt-assembly concern; the
// human transcript projection stays unlabelled.
func labelLine(origin types.Origin, line string) string {
	return "- [" + string(origin) + "] " + strings.TrimPrefix(line, "- ")
}

// promptSections is the event data a user prompt is assembled from. The
// live cycle fills it from durable reads; the offline recall probe fills
// it from an explicitly filtered snapshot (design v2 section 6).
type promptSections struct {
	Digest    []types.Event // public stream events (candidates)
	Recv      []types.Event // own private stream (received)
	Sent      []types.Event // own private-sent stream (sent)
	Res       *world.ReadResult
	NoEvents  string // overrides the "New events" section (probe snapshot)
	Budget    *types.PromptBudgetConfig
	Triggers  []types.Event // the cycle's trigger events (relevance query)
	SysTokens int           // estimated tokens of the system prompt
	// StatsOut, when set (live cycle), receives retrieval/overflow stats
	// used by the M2 consolidation trigger.
	StatsOut *PromptStats
	// BreakdownOut, when set, receives the budget breakdown of THIS
	// assembly (gap 1). Same code path as the live cycle.
	BreakdownOut *PromptBudgetBreakdown
}

// PromptStats reports what the budgeted assembly did, for the M2
// consolidation trigger and the retrieval metrics.
type PromptStats struct {
	OverflowTokens      int // authorized history tokens M1 could not fit
	RetrievalCandidates int
	RetrievalSelected   int
}

// SectionBudget reports where one prompt section's allocated tokens
// went. Demand is the estimated tokens of all candidate lines; allocated
// is what the section got after share redistribution; full/excerpt are
// what the rendered full-text lines and excerpt lines consumed; left over
// is the allocation neither used. Gap 1 (issue-gaps): the probe reports
// these per section so it is visible WHY the prompt stops below its total
// while messages are missing.
type SectionBudget struct {
	Demand    int `json:"demand"`
	Allocated int `json:"allocated"`
	FullText  int `json:"full_text_used"`
	Excerpt   int `json:"excerpt_used"`
	LeftOver  int `json:"left_over"`
}

// PromptBudgetBreakdown is the full picture of one prompt assembly:
// where the total went (system prompt, fixed sections, new events,
// remainder) and what each selection section did with its allocation.
// Filled by assembleUserPrompt itself — the live cycle's exact code path —
// never re-computed alongside it.
type PromptBudgetBreakdown struct {
	TotalTokens   int           `json:"total_tokens"`
	SystemPrompt  int           `json:"system_prompt_tokens"`
	FixedSections int           `json:"fixed_sections_tokens"`
	NewEvents     int           `json:"new_events_tokens"`
	Remainder     int           `json:"remainder_tokens"`
	Private       SectionBudget `json:"private"`
	Public        SectionBudget `json:"public"`
	Notes         SectionBudget `json:"notes"`
	Carryover     SectionBudget `json:"carryover"`
}

// promptBudget resolves the effective budget config: an explicit override
// (probe), then the durable session config, then the documented defaults
// (configs written before the budget existed carry zeros).
func (a *Agent) promptBudget(override *types.PromptBudgetConfig) types.PromptBudgetConfig {
	if override != nil && override.TotalTokens > 0 {
		return *override
	}
	pb := a.hub.Config().PromptBudget
	if pb.TotalTokens <= 0 {
		pb = DefaultPromptBudget()
	}
	return pb
}

func (a *Agent) userPrompt(ctx context.Context, res *world.ReadResult, sysTokens int, stats *PromptStats) string {
	digest, _ := a.hub.ListEventsAfter(ctx, a.id, types.StreamPublic, 0, 0)
	recv, _ := a.hub.ListEventsAfter(ctx, a.id, types.PrivateStream(a.id), 0, 0)
	sent, _ := a.hub.ListEventsAfter(ctx, a.id, types.PrivateSentStream(a.id), 0, 0)
	var trig []types.Event
	for _, stream := range []types.StreamID{types.StreamPublic, types.StreamState, types.StreamInterventions, types.PrivateStream(a.id)} {
		trig = append(trig, res.Batches[stream]...)
	}
	pb := a.promptBudget(nil)
	return a.assembleUserPrompt(ctx, promptSections{
		Digest: digest, Recv: recv, Sent: sent, Res: res,
		Budget: &pb, Triggers: trig, SysTokens: sysTokens, StatsOut: stats,
	})
}

// assembleUserPrompt renders the user prompt from explicit sections. It is
// the single rendering path for both the live cycle and the probe, so the
// probe measures the exact prompt structure the agent gets.
func (a *Agent) assembleUserPrompt(ctx context.Context, s promptSections) string {
	pb := a.promptBudget(s.Budget)

	// --- fixed sections: topic + world state (never truncated) -----------
	var head strings.Builder
	fmt.Fprintf(&head, "## Topic\n%s\n\n", a.hub.Topic())
	head.WriteString("## World state (observable)\n")
	snap := a.hub.StateSnapshot()
	if len(snap) == 0 {
		head.WriteString("(empty)\n")
	} else {
		keys := make([]string, 0, len(snap))
		for k := range snap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v, _ := json.Marshal(snap[k].Value)
			fmt.Fprintf(&head, "%s (set by %s at seq %d)\n", labelLine(types.OriginRatified, "- "+k+" = "+string(v)), snap[k].Writer, snap[k].Seq)
		}
	}
	head.WriteByte('\n')

	// --- new events since the last cycle (never truncated, with one
	//     documented fallback: M1 selection if they alone exceed the
	//     window; design section 5) -----------------------------------------
	newEntries := a.newEventEntries(s)
	newTokens := 0
	for _, e := range newEntries {
		newTokens += EstimateTokens(e.line)
	}
	if s.NoEvents != "" {
		newTokens = EstimateTokens(s.NoEvents)
	}

	trigSet := TriggerTermSet(a.id, a.hub.Config().Agents, stateKeys(snap), s.Triggers)

	// --- candidate sets, computed once: the section budgets are allocated
	//     against their DEMAND first (issue #2). -----------------------------
	pubCands := PublicCandidates(s.Digest)
	privCands := PrivateCandidates(s.Recv, s.Sent)
	noteEntries := a.currentNoteEntries(ctx)
	demandNotes := 0
	for _, e := range noteEntries {
		line := labelLine(types.OriginInferred, "- "+e.Summary+" (note "+e.MemoryID+")")
		demandNotes += EstimateTokens(line)
	}

	fixed := EstimateTokens(head.String()) + s.SysTokens
	avail := pb.TotalTokens - fixed - newTokens
	var remainder int
	if pb.TotalTokens-fixed > 0 && newTokens > pb.TotalTokens-fixed {
		// The new-events section alone exceeds the window: select within
		// the whole available budget; the share sections get nothing.
		cands := make([]retrievalCandidate, 0, len(newEntries))
		for _, e := range newEntries {
			cands = append(cands, retrievalCandidate{Event: e.ev, Line: e.line})
		}
		selected := selectWithinBudget(a.id, pb, cands, trigSet, pb.TotalTokens-fixed)
		keep := eventSet(selected)
		var filtered []newEventEntry
		for _, e := range newEntries {
			if keep[e.ev.EventID] {
				filtered = append(filtered, e)
			}
		}
		displaced := 0
		for _, c := range cands {
			if !keep[c.Event.EventID] {
				displaced += EstimateTokens(c.Line)
			}
		}
		newEntries = filtered
		newTokens = 0
		for _, e := range newEntries {
			newTokens += EstimateTokens(e.line)
		}
		if s.StatsOut != nil {
			s.StatsOut.OverflowTokens += displaced
			s.StatsOut.RetrievalCandidates += len(cands)
			s.StatsOut.RetrievalSelected += len(filtered)
		}
		remainder = 0
	} else if avail > 0 {
		remainder = avail
	}

	privateBudget, publicBudget, notesBudget := allocateBudgetShares(pb, remainder, demandOfCandidates(privCands), demandOfCandidates(pubCands), demandNotes)
	publicDemand := demandOfCandidates(pubCands)
	privateDemand := demandOfCandidates(privCands)

	// --- carryover: fetched up front so the breakdown can report its
	//     demand even when the section renders nothing (gap 1) ---------------
	carryOn := a.hub.CarryoverEnabled()
	var carryEntries []types.CarryoverEntry
	if carryOn {
		carryEntries, _ = a.hub.ListCarryover(ctx, a.id) // an unreadable file renders nothing
	}
	carryBudget := 0
	carryDemand := 0
	if carryOn {
		carryBudget = int(pb.CarryoverShare * float64(remainder))
		capTokens := pb.CarryoverCap
		if capTokens <= 0 {
			capTokens = DefaultCarryoverCapTokens
		}
		if carryBudget > capTokens {
			carryBudget = capTokens
		}
		for _, e := range carryEntries {
			line := labelLine(types.OriginInferred, fmt.Sprintf("- [%s] %s (carryover %s)", e.Kind, e.Summary, e.MemoryID))
			carryDemand += EstimateTokens(line)
		}
	}
	carryUsed := 0

	// --- public conversation (budget-driven; M1 selection on overflow;
	//     marked excerpts of the best non-fitting candidates with what is
	//     left of the section's budget — issue #2) --------------------------
	var b strings.Builder
	b.WriteString(head.String())
	b.WriteString("## Public conversation (recent)\n")
	selectedPublic, rankedPublic, _ := selectDetailed(a.id, pb, pubCands, trigSet, publicBudget)
	pubKeep := eventSet(selectedPublic)
	renderedPublic := 0
	pubTokens := 0
	for _, c := range pubCands {
		if pubKeep[c.Event.EventID] {
			b.WriteString(labelLine(types.OriginWitnessed, c.Line) + "\n")
			renderedPublic++
			pubTokens += EstimateTokens(c.Line)
		}
	}
	pubExcerpts, pubExcerptToks := renderExcerpts(&b, rankedPublic, pubKeep, pubTokens, publicBudget)
	renderedPublic += pubExcerpts
	if renderedPublic == 0 {
		b.WriteString("(nothing yet — the session may be opening; you may initiate)\n")
	}
	b.WriteByte('\n')
	if s.StatsOut != nil {
		s.StatsOut.OverflowTokens += publicDemand - pubTokens
		s.StatsOut.RetrievalCandidates += len(pubCands)
		s.StatsOut.RetrievalSelected += renderedPublic
	}

	// --- private exchanges (design v2 M0/M1): the agent's OWN received and
	//     sent private messages. Only this agent's streams are read (R2.7);
	//     a session created before the sender-copy stream existed simply has
	//     no sent entries — not an error. ------------------------------------
	privFullToks, privExcerptToks := a.renderPrivateExchanges(&b, s, pb, trigSet, privCands, privateBudget)

	// --- consolidated notes (design v2 M2): the agent's OWN memory index,
	//     rendered with the inferred label within its budget share. Only
	//     the owning agent reads its index (R2.7). ---------------------------
	notesUsed := a.renderNotes(&b, noteEntries, notesBudget)

	// --- carryover memory (design v2 M4, opt-in): the agent's OWN
	//     cross-session entries, rendered with the inferred label within
	//     its budget share AND the configured carryover_cap (issue #8).
	//     Rendered only when the session opted in and there is something
	//     to carry; only the owning agent reads its file (R2.7, R5.1).
	if carryOn {
		carryUsed = a.renderCarryover(&b, carryEntries, carryBudget)
	}

	// --- new events section --------------------------------------------------
	b.WriteString("## New events since your last cycle\n")
	if s.NoEvents != "" {
		b.WriteString(s.NoEvents + "\n")
	} else if len(newEntries) == 0 {
		b.WriteString("(none)\n")
	} else {
		for _, e := range newEntries {
			b.WriteString(labelLine(types.OriginWitnessed, e.line) + "\n")
		}
	}

	// --- budget breakdown (gap 1): the exact numbers of THIS assembly, so
	//     the probe reports where the budget went instead of an estimate.
	if s.BreakdownOut != nil {
		leftover := func(alloc, full, excerpt int) int {
			if l := alloc - full - excerpt; l > 0 {
				return l
			}
			return 0
		}
		*s.BreakdownOut = PromptBudgetBreakdown{
			TotalTokens:   pb.TotalTokens,
			SystemPrompt:  s.SysTokens,
			FixedSections: EstimateTokens(head.String()),
			NewEvents:     newTokens,
			Remainder:     remainder,
			Private:       SectionBudget{Demand: privateDemand, Allocated: privateBudget, FullText: privFullToks, Excerpt: privExcerptToks, LeftOver: leftover(privateBudget, privFullToks, privExcerptToks)},
			Public:        SectionBudget{Demand: publicDemand, Allocated: publicBudget, FullText: pubTokens, Excerpt: pubExcerptToks, LeftOver: leftover(publicBudget, pubTokens, pubExcerptToks)},
			Notes:         SectionBudget{Demand: demandNotes, Allocated: notesBudget, FullText: notesUsed, LeftOver: leftover(notesBudget, notesUsed, 0)},
			Carryover:     SectionBudget{Demand: carryDemand, Allocated: carryBudget, FullText: carryUsed, LeftOver: leftover(carryBudget, carryUsed, 0)},
		}
	}
	return b.String()
}

// DefaultCarryoverCapTokens is the fallback hard cap on the carryover
// section when a session config has no carryover_cap (design v2 section
// 5: carryover share 10%, cap 500 tokens). Issue #8: the render honours
// the CONFIGURED cap, and entries render newest first.
const DefaultCarryoverCapTokens = 500

// renderCarryover renders the agent's own cross-session carryover memory.
// Nothing is rendered when there are no entries; the section is bounded
// by min(share, configured cap). Entries render NEWEST FIRST (issue #8)
// so the most recent session survives the cap; the newest entry is never
// skipped — it is truncated to the remaining budget at a word boundary.
// Entries left out are counted in the metrics and noted in the section.
// Returns the tokens the rendered lines consumed (gap 1: breakdown).
func (a *Agent) renderCarryover(b *strings.Builder, entries []types.CarryoverEntry, budget int) int {
	if len(entries) == 0 {
		return 0
	}
	b.WriteString("## Carryover from previous sessions (may be wrong)\n")
	used := 0
	rendered := 0
	omitted := 0
	for i := len(entries) - 1; i >= 0; i-- { // newest first (issue #8)
		e := entries[i]
		line := labelLine(types.OriginInferred, fmt.Sprintf("- [%s] %s (carryover %s)", e.Kind, e.Summary, e.MemoryID))
		toks := EstimateTokens(line)
		if used+toks <= budget {
			used += toks
			b.WriteString(line + "\n")
			rendered++
			continue
		}
		// The newest entry is never skipped: cut it to the remaining
		// budget at a word boundary (issue #8). Earlier entries that do
		// not fit are left out and counted.
		if rendered == 0 {
			overhead := EstimateTokens(labelLine(types.OriginInferred, fmt.Sprintf("- [%s]  (carryover %s)", e.Kind, e.MemoryID)))
			if room := budget - used - overhead - 1; room > 8 { // 1 token slack for the ellipsis
				cut := cutSummaryToRunes(e.Summary, room*4-4)
				cutLine := labelLine(types.OriginInferred, fmt.Sprintf("- [%s] %s (carryover %s)", e.Kind, cut, e.MemoryID))
				if cutToks := EstimateTokens(cutLine); cutToks > 0 && used+cutToks <= budget {
					used += cutToks
					b.WriteString(cutLine + "\n")
					rendered++
					continue
				}
			}
		}
		omitted++
	}
	if rendered == 0 {
		b.WriteString("(no carryover fits the current budget share)\n")
	}
	if omitted > 0 {
		fmt.Fprintf(b, "(%d carryover entries are outside the current budget share)\n", omitted)
		if a.hub != nil {
			a.hub.RecordCarryoverOmitted(omitted)
		}
	}
	b.WriteByte('\n')
	return used
}

// cutSummaryToRunes cuts s to at most n runes at a word boundary and
// marks the cut with an ellipsis.
func cutSummaryToRunes(s string, n int) string {
	if n < 8 || utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)[:n]
	if i := lastSpaceIndex(r); i > n/2 {
		r = r[:i]
	}
	return strings.TrimRight(string(r), " ,;:.") + " […]"
}

// currentNoteEntries returns the agent's non-superseded memory entries in
// append order (the render order of the notes section). Only the owning
// agent's index is read (R2.7).
func (a *Agent) currentNoteEntries(ctx context.Context) []types.MemoryEntry {
	entries, err := a.hub.ListMemories(ctx, a.id)
	if err != nil {
		return nil
	}
	superseded := map[string]bool{}
	for _, e := range entries {
		if e.Supersedes != "" {
			superseded[e.Supersedes] = true
		}
	}
	var out []types.MemoryEntry
	for _, e := range entries {
		if !superseded[e.MemoryID] {
			out = append(out, e)
		}
	}
	return out
}

// renderNotes renders the agent's own consolidated memory (design v2
// M2): "## Your own notes (may be wrong)", inferred label, within the
// notes budget share. Superseded entries are hidden but never deleted
// (supersede-with-reference); the caller passes the current (non-
// superseded) entries so the demand estimate and the render agree.
func (a *Agent) renderNotes(b *strings.Builder, entries []types.MemoryEntry, budget int) int {
	b.WriteString("## Your own notes (may be wrong)\n")
	if len(entries) == 0 {
		b.WriteString("(no notes yet)\n")
		b.WriteByte('\n')
		return 0
	}
	used := 0
	rendered := 0
	omitted := 0
	for _, e := range entries {
		line := labelLine(types.OriginInferred, "- "+e.Summary+" (note "+e.MemoryID+")")
		toks := EstimateTokens(line)
		if used+toks > budget {
			omitted++
			continue
		}
		used += toks
		b.WriteString(line + "\n")
		rendered++
	}
	if rendered == 0 {
		b.WriteString("(no current notes)\n")
	}
	if omitted > 0 {
		fmt.Fprintf(b, "(%d older notes are outside the current budget share)\n", omitted)
	}
	b.WriteByte('\n')
	return used
}

func eventSet(evs []types.Event) map[string]bool {
	out := make(map[string]bool, len(evs))
	for _, ev := range evs {
		out[ev.EventID] = true
	}
	return out
}

func stateKeys(snap map[string]world.StateView) []string {
	keys := make([]string, 0, len(snap))
	for k := range snap {
		keys = append(keys, k)
	}
	return keys
}

func (a *Agent) renderPrivateExchanges(b *strings.Builder, s promptSections, pb types.PromptBudgetConfig, trigSet map[string]struct{}, cands []retrievalCandidate, budget int) (fullToks, excerptToks int) {
	b.WriteString("## Your private exchanges\n")
	selected, ranked, _ := selectDetailed(a.id, pb, cands, trigSet, budget)
	keep := eventSet(selected)
	rendered := false
	privTokens := 0
	for _, c := range cands {
		if keep[c.Event.EventID] {
			b.WriteString(labelLine(types.OriginWitnessed, c.Line) + "\n")
			rendered = true
			privTokens += EstimateTokens(c.Line)
		}
	}
	// Excerpt fallback (issue #2): what is left of the section's budget
	// goes to marked excerpts of the best-scoring candidates that did not
	// fit as full text. Full-text lines are never replaced. Excerpts do
	// NOT reduce the overflow stat: the full text is still not fitted,
	// which is what the consolidation trigger measures.
	fullTokens := privTokens
	privExcerpts, privExcerptToks := renderExcerpts(b, ranked, keep, privTokens, budget)
	if s.StatsOut != nil {
		total := 0
		for _, c := range cands {
			total += EstimateTokens(c.Line)
		}
		s.StatsOut.OverflowTokens += total - fullTokens
		s.StatsOut.RetrievalCandidates += len(cands)
		s.StatsOut.RetrievalSelected += len(selected)
	}
	rendered = rendered || privExcerpts > 0
	if !rendered {
		if len(cands) == 0 {
			b.WriteString("(no private messages yet)\n")
		} else {
			b.WriteString("(all private messages are outside the current budget share)\n")
		}
	} else {
		b.WriteString("These exchanges are private to you. Never quote their text verbatim in the public conversation.\n")
	}
	b.WriteByte('\n')
	return fullTokens, privExcerptToks
}

// allocateBudgetShares splits the remainder among the three selection
// sections (issue #2): each takes min(its share, its demand); the tokens
// a section does not need are released and given to the over-demand
// sections in the order private, public, notes (private first when both
// compete). Carryover is NOT part of the redistribution — it keeps its
// share and cap. Deterministic for the same inputs.
func allocateBudgetShares(pb types.PromptBudgetConfig, remainder, demandPrivate, demandPublic, demandNotes int) (priv, pub, notes int) {
	priv = int(pb.PrivateShare * float64(remainder))
	pub = int(pb.PublicShare * float64(remainder))
	notes = int(pb.NotesShare * float64(remainder))
	released := 0
	if demandPrivate < priv {
		released += priv - demandPrivate
		priv = demandPrivate
	}
	if demandPublic < pub {
		released += pub - demandPublic
		pub = demandPublic
	}
	if demandNotes < notes {
		released += notes - demandNotes
		notes = demandNotes
	}
	give := func(alloc *int, demand int) {
		if released <= 0 || demand <= *alloc {
			return
		}
		extra := demand - *alloc
		if extra > released {
			extra = released
		}
		*alloc += extra
		released -= extra
	}
	give(&priv, demandPrivate)
	give(&pub, demandPublic)
	give(&notes, demandNotes)
	return priv, pub, notes
}

func demandOfCandidates(cands []retrievalCandidate) int {
	total := 0
	for _, c := range cands {
		total += EstimateTokens(c.Line)
	}
	return total
}

// ExcerptChars is the text length of the excerpt fallback (issue #2).
const ExcerptChars = 240

// excerptMarker marks a rendered excerpt; the recall probe counts it.
const excerptMarker = "[excerpt, full text omitted]"

// renderExcerpts appends marked excerpts of the highest-ranked candidates
// that did NOT fit as full text, within the section's remaining budget
// (issue #2). Excerpts are capped at ExcerptChars, cut at a word
// boundary, labelled witnessed like full-text lines. Full-text lines are
// never replaced. Returns the number of excerpts rendered and the tokens
// those excerpt lines consumed.
func renderExcerpts(b *strings.Builder, ranked []retrievalCandidate, keep map[string]bool, used, budget int) (int, int) {
	n := 0
	startUsed := used
	for _, c := range ranked {
		if keep[c.Event.EventID] {
			continue
		}
		line, ok := excerptLine(c.Event)
		if !ok {
			continue
		}
		labelled := labelLine(types.OriginWitnessed, line)
		toks := EstimateTokens(labelled)
		if used+toks > budget {
			continue
		}
		b.WriteString(labelled + "\n")
		used += toks
		n++
	}
	return n, used - startUsed
}

// excerptLine renders the marked-excerpt line for one event: the same
// header as the full-text line, the first ExcerptChars of the message
// text cut at a word boundary, and the marker. Events without decodable
// text get no excerpt.
func excerptLine(ev types.Event) (string, bool) {
	text, ok := eventPayloadText(ev)
	if !ok || strings.TrimSpace(text) == "" {
		return "", false
	}
	head := fmt.Sprintf("- [%s#%d] %s %s", ev.StreamID, ev.StreamSeq, ev.Actor, ev.EventType)
	cut := text
	if r := []rune(cut); len(r) > ExcerptChars {
		cut = string(r[:ExcerptChars])
		if i := lastSpaceIndex([]rune(cut)); i > ExcerptChars/2 {
			cut = string([]rune(cut)[:i])
		}
		cut = strings.TrimRight(cut, " ,;:.")
	}
	// Message text can carry raw newlines: an excerpt stays ONE line.
	cut = strings.Join(strings.Fields(cut), " ")
	return head + ": " + cut + " " + excerptMarker, true
}

// eventPayloadText decodes the message text of a conversation event.
func eventPayloadText(ev types.Event) (string, bool) {
	switch ev.EventType {
	case types.EventMessage:
		pl, err := types.DecodeMessage(ev.Payload)
		return pl.Text, err == nil
	case types.EventPrivateNote, types.EventPrivateWhisper:
		pl, err := types.DecodePrivateNote(ev.Payload)
		return pl.Text, err == nil
	case types.EventPrivateNoteSent, types.EventPrivateWhisperSent:
		pl, err := types.DecodePrivateSent(ev.Payload)
		return pl.Text, err == nil
	}
	return "", false
}

// newEventEntry is one rendered post-cursor event.
type newEventEntry struct {
	ev   types.Event
	line string
}

// newEventEntries renders the post-cursor events of this cycle, in
// stream/seq order, skipping echoes of own writes (R3.10) and the control
// plane (lifecycle).
func (a *Agent) newEventEntries(s promptSections) []newEventEntry {
	if s.NoEvents != "" {
		return nil
	}
	var entries []newEventEntry
	for _, stream := range []types.StreamID{types.StreamPublic, types.StreamState, types.StreamInterventions, types.PrivateStream(a.id)} {
		for _, ev := range s.Res.Batches[stream] {
			if isEcho(a.id, ev) {
				continue // R3.10: echoes of own writes are distinguished by event identity
			}
			if ev.EventType == types.EventLifecycle {
				continue // control plane, not conversation
			}
			if line := formatEventLine(ev); line != "" {
				entries = append(entries, newEventEntry{ev: ev, line: line})
			}
		}
	}
	return entries
}

// legacyProbePrompt reproduces the PRE-STEP-1 prompt builder: the flat
// ContextWindow public digest and the post-cursor "new events" section,
// with NO private exchanges section (a received whisper vanished once the
// cursor passed it; a sent whisper was never shown at all). It exists
// only as the recall-probe measurement baseline (design v2 section 6) —
// the live cycle never uses it.
func (a *Agent) legacyProbePrompt(digest []types.Event) string {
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
	b.WriteString("## Public conversation (recent)\n")
	if len(digest) > 0 {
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
	b.WriteString("## New events since your last cycle\n(none)\n")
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

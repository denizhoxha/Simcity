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

// Prompt assembly: only explicitly authorized context is selected
// here — the agent's own dossier, the observable world state, the public
// transcript digest, and events from streams the agent is authorized to
// read (public, state, interventions, and its OWN private and private-sent
// streams). Other agents' private events and the observer-only private
// index are never included.
//
// Budget shares: persona, rules,
// world state and "new events since your last cycle" are never truncated
// (the new-events section falls back to scored selection only if it alone
// exceeds the window). The remainder is split into fixed shares for
// private exchanges, the public conversation, consolidated notes and
// carryover; when a section's candidates exceed its share, scored selection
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
	if rooms := a.hub.RoomsForAgent(a.id); a.hub.Config().Rooms != nil && rooms != nil {
		// Rooms declaration: name the agent's rooms and how a say picks
		// one. Sessions without a declaration keep this prompt byte-identical.
		b.WriteString("## Your rooms\n")
		b.WriteString("You are in the rooms: " + strings.Join(rooms, ", ") + ".\n")
		b.WriteString("Each room has its own conversation, visible only to its members. A say posts to one room: set \"room\" to its id. Omit \"room\" to speak in the room of the events that woke you; when you are in several rooms and none of them woke you, set it explicitly.\n")
		b.WriteString("You may note or whisper to any agent you share a room with.\n\n")
	}
	b.WriteString(a.humanSystemSection())
	if guidance, ok := a.persona.DecisionGuidanceOverride(); ok {
		// decision-guidance.md overrides the decision prompt per persona
		// It is additive to the dossier: the persona keeps who it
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

// labelLine stamps an origin label onto a rendered prompt
// line: "- [witnessed] ...". Labels are a prompt-assembly concern; the
// human transcript projection stays unlabelled.
func labelLine(origin types.Origin, line string) string {
	return "- [" + string(origin) + "] " + strings.TrimPrefix(line, "- ")
}

// promptSections is the event data a user prompt is assembled from. The
// live cycle fills it from durable reads; the offline recall probe fills
// it from an explicitly filtered snapshot.
type promptSections struct {
	Digest []types.Event // public stream events (candidates)
	// Rooms, when set (a rooms declaration), switches the public section
	// to one subsection per room: Rooms lists the agent's rooms (sorted)
	// and RoomEvents maps each room id to its stream's events. Both nil
	// keeps the single public stream rendering byte-identical.
	Rooms      []string
	RoomEvents map[string][]types.Event
	Recv       []types.Event // own private stream (received)
	Sent       []types.Event // own private-sent stream (sent)
	Res        *world.ReadResult
	NoEvents   string // overrides the "New events" section (probe snapshot)
	Budget     *types.PromptBudgetConfig
	Triggers   []types.Event // the cycle's trigger events (relevance query)
	SysTokens  int           // estimated tokens of the system prompt
	// StatsOut, when set (live cycle), receives retrieval/overflow stats
	// used by the consolidation trigger.
	StatsOut *PromptStats
	// BreakdownOut, when set, receives the budget breakdown of THIS
	// assembly. Same code path as the live cycle.
	BreakdownOut *PromptBudgetBreakdown
}

// PromptStats reports what the budgeted assembly did, for the
// consolidation trigger and the retrieval metrics.
type PromptStats struct {
	OverflowTokens      int // authorized history tokens retrieval could not fit
	RetrievalCandidates int
	RetrievalSelected   int
}

// SectionBudget reports where one prompt section's allocated tokens
// went. Demand is the estimated tokens of all candidate lines; allocated
// is what the section got after share redistribution; full/excerpt are
// what the rendered full-text lines and excerpt lines consumed; left over
// is the allocation neither used. The probe reports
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
	// PublicByRoom breaks the public share down per room when the session
	// declares rooms; absent otherwise. Its entries sum to Public.
	PublicByRoom map[string]SectionBudget `json:"public_by_room,omitempty"`
	Notes        SectionBudget            `json:"notes"`
	Carryover    SectionBudget            `json:"carryover"`
	// UnspentTokens is what the assembly STILL could not use after the
	// tail offer: the sections' leftovers net of what the tail
	// spent across sections, plus any carryover leftover. When candidates
	// are missing, this is the number to compare against the size of the
	// smallest unrendered excerpt.
	UnspentTokens int `json:"unspent_tokens"`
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
	var digest []types.Event
	var rooms []string
	roomEvents := map[string][]types.Event{}
	if a.hub.Config().Rooms != nil {
		// Rooms declaration: the public section is one subsection per room
		// the agent is in; each room's events come from its own authorized
		// stream (the lobby's are the public stream's).
		rooms = a.hub.RoomsForAgent(a.id)
		for _, room := range rooms {
			stream := types.RoomStream(room)
			if room == types.LobbyRoomID {
				stream = types.StreamPublic
			}
			evs, err := a.hub.ListEventsAfter(ctx, a.id, stream, 0, 0)
			if err != nil {
				continue // not a member (or unreadable): the room renders nothing
			}
			roomEvents[room] = evs
		}
	} else {
		digest, _ = a.hub.ListEventsAfter(ctx, a.id, types.StreamPublic, 0, 0)
	}
	recv, _ := a.hub.ListEventsAfter(ctx, a.id, types.PrivateStream(a.id), 0, 0)
	sent, _ := a.hub.ListEventsAfter(ctx, a.id, types.PrivateSentStream(a.id), 0, 0)
	var trig []types.Event
	for _, stream := range a.cycleStreams(res) {
		trig = append(trig, res.Batches[stream]...)
	}
	pb := a.promptBudget(nil)
	return a.assembleUserPrompt(ctx, promptSections{
		Digest: digest, Rooms: rooms, RoomEvents: roomEvents,
		Recv: recv, Sent: sent, Res: res,
		Budget: &pb, Triggers: trig, SysTokens: sysTokens, StatsOut: stats,
	})
}

// cycleStreams lists the streams a cycle reads its trigger events from,
// in the render order the new-events section uses: the conversation
// streams first (the public stream, then the agent's rooms sorted by id),
// then state, interventions and the agent's own private stream.
func (a *Agent) cycleStreams(res *world.ReadResult) []types.StreamID {
	if a.hub.Config().Rooms == nil {
		return []types.StreamID{types.StreamPublic, types.StreamState, types.StreamInterventions, types.PrivateStream(a.id)}
	}
	out := []types.StreamID{types.StreamPublic}
	for _, room := range a.hub.RoomsForAgent(a.id) {
		if room != types.LobbyRoomID {
			out = append(out, types.RoomStream(room))
		}
	}
	return append(out, types.StreamState, types.StreamInterventions, types.PrivateStream(a.id))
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

	// --- session goal section: a fixed section like the
	//     world state — never truncated, labelled ratified, counted in the
	//     fixed-section budget. Rendered ONLY when a goal is configured
	//     and visible: a session without a goal keeps a byte-identical
	//     prompt, and a hidden goal mentions nothing of the mechanics.
	if g := a.hub.Config().Goal; g != nil && g.Visible {
		prog := a.hub.GoalProgress()
		head.WriteString("## Session goal\n")
		cond := goalConditionSentence(g)
		if g.Endorsements > 1 {
			cond += fmt.Sprintf(" and %d participants have endorsed the same value by setting `%s/endorse/<your name>`", g.Endorsements, g.Key)
			cond += ". Setting your own endorsement key is how you support an outcome."
			head.WriteString(labelLine(types.OriginRatified, "- "+cond) + "\n")
			tallyLine := "no endorsements yet"
			if len(prog.Tally) > 0 {
				parts := make([]string, 0, len(prog.Tally))
				for _, t := range prog.Tally {
					parts = append(parts, fmt.Sprintf("%s: %s (%d of %d)", string(t.Value), strings.Join(t.Endorsers, ", "), len(t.Endorsers), g.Endorsements))
				}
				tallyLine = strings.Join(parts, "; ")
			}
			head.WriteString(labelLine(types.OriginRatified, "- Tally: "+tallyLine+".") + "\n")
		} else {
			cond += "."
			head.WriteString(labelLine(types.OriginRatified, "- "+cond) + "\n")
			progLine := ""
			if len(prog.Value) == 0 {
				progLine = fmt.Sprintf("Current: %s has no value yet (0 of %d endorsed).", g.Key, g.Endorsements)
			} else {
				who := "nobody"
				if len(prog.Endorsers) > 0 {
					who = strings.Join(prog.Endorsers, ", ")
				}
				progLine = fmt.Sprintf("Current: %s = %s; endorsed by %s (%d of %d).", g.Key, string(prog.Value), who, len(prog.Endorsers), g.Endorsements)
			}
			head.WriteString(labelLine(types.OriginRatified, "- "+progLine) + "\n")
		}
		head.WriteByte('\n')
	}

	// --- open courtesy waits for a disclosed human: a fixed section,
	//     rendered only while one is open in one of the agent's rooms.
	head.WriteString(a.openWaitSection())

	// --- new events since the last cycle (never truncated, with one
	//     documented fallback: scored selection if they alone exceed
	//     the window) -----------------------------------------
	newEntries := a.newEventEntries(s)
	newTokens := 0
	for _, e := range newEntries {
		newTokens += EstimateTokens(e.line)
	}
	if s.NoEvents != "" {
		newTokens = EstimateTokens(s.NoEvents)
	}

	trigSet := TriggerTermSet(a.id, a.hub.Participants(), stateKeys(snap), s.Triggers)

	// --- candidate sets, computed once: the section budgets are allocated
	//     against their DEMAND first. -----------------------------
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

	// --- carryover: fetched up front so the breakdown can report its
	//     demand even when the section renders nothing AND its
	//     share can take part in the redistribution ----------------
	carryOn := a.hub.CarryoverEnabled()
	var carryEntries []types.CarryoverEntry
	if carryOn {
		carryEntries, _ = a.hub.ListCarryover(ctx, a.id) // an unreadable file renders nothing
	}
	carryCap := pb.CarryoverCap
	if carryCap <= 0 {
		carryCap = DefaultCarryoverCapTokens
	}
	carryShare := int(pb.CarryoverShare * float64(remainder))
	if carryShare > carryCap {
		carryShare = carryCap
	}
	carryDemand := 0
	if carryOn {
		for _, e := range carryEntries {
			line := labelLine(types.OriginInferred, fmt.Sprintf("- [%s] %s (carryover %s)", e.Kind, e.Summary, e.MemoryID))
			carryDemand += EstimateTokens(line)
		}
	}
	privateDemand := demandOfCandidates(privCands)
	publicDemand := 0
	if s.Rooms != nil {
		for _, room := range s.Rooms {
			publicDemand += demandOfCandidates(PublicCandidates(s.RoomEvents[room]))
		}
	} else {
		publicDemand = demandOfCandidates(pubCands)
	}
	privateBudget, publicBudget, notesBudget, carryBudget := allocateBudgetShares(pb, remainder, privateDemand, publicDemand, demandNotes, carryShare, carryDemand)
	if s.Rooms != nil {
		// Per-room rendering: do NOT cap the public share at the rooms'
		// total demand. The split hands each room a share of the whole;
		// each room's selection caps what it renders, and the unused
		// public tokens come back through the tail offer. Capping first
		// would let the split's per-room rounding drop a message the
		// total demand would have fitted.
		publicBudget = int(pb.PublicShare * float64(remainder))
	}

	// --- public conversation lines (budget-driven; coverage before depth,
	//     every public message that addresses the agent gets a line —
	//     full text when it fits, a marked excerpt when it does not; other
	//     candidates follow by score). With a rooms declaration this is one
	//     subsection per room: the public share is split among the agent's
	//     rooms (the triggering room gets at least half) and each room
	//     selects exactly as the single public section does. Without one,
	//     the section renders as it always did. -----------------------
	publicMustCover := func(ev types.Event) bool {
		if ev.EventType != types.EventMessage {
			return false
		}
		pl, err := types.DecodeMessage(ev.Payload)
		return err == nil && namesAgent(pl.Text, a.id)
	}
	var roomSections []roomSection
	var pubLines strings.Builder
	var pubPlan coveragePlan
	pubLine := map[string]bool{}
	var pubTokens, pubExcerptToks int
	if s.Rooms != nil {
		demands := map[string]int{}
		for _, room := range s.Rooms {
			demands[room] = demandOfCandidates(PublicCandidates(s.RoomEvents[room]))
		}
		allocs := splitPublicBudget(s.Rooms, publicBudget, a.triggerRoom(s.Triggers), a.roomActivity(s), demands)
		for _, room := range s.Rooms {
			var buf strings.Builder
			rs := roomSection{room: room, cands: PublicCandidates(s.RoomEvents[room]), alloc: allocs[room]}
			rs.demand = demands[room]
			rs.plan = planSelection(a.id, pb, rs.cands, trigSet, rs.alloc, publicMustCover)
			rs.full, rs.excerpt = renderPlanned(&buf, rs.cands, rs.plan)
			rs.text = buf.String() // the builder stays local: it is never copied
			rs.lines = map[string]bool{}
			for id := range rs.plan.full {
				rs.lines[id] = true
			}
			for id := range rs.plan.excerpt {
				rs.lines[id] = true
			}
			roomSections = append(roomSections, rs)
			pubTokens += rs.full
			pubExcerptToks += rs.excerpt
		}
	} else {
		pubPlan = planSelection(a.id, pb, pubCands, trigSet, publicBudget, publicMustCover)
		pubTokens, pubExcerptToks = renderPlanned(&pubLines, pubCands, pubPlan)
		for id := range pubPlan.full {
			pubLine[id] = true
		}
		for id := range pubPlan.excerpt {
			pubLine[id] = true
		}
	}

	// --- private exchange lines: the agent's OWN received
	//     and sent private messages — ALL of them are must-cover:
	//     none may silently vanish. Only this agent's streams are read;
	//     a session created before the sender-copy stream existed simply has
	//     no sent entries — not an error. ------------------------------------
	privateMustCover := func(types.Event) bool { return true }
	var privLines strings.Builder
	privPlan := planSelection(a.id, pb, privCands, trigSet, privateBudget, privateMustCover)
	privTokens, privExcerptToks := renderPlanned(&privLines, privCands, privPlan)
	privLine := map[string]bool{}
	for id := range privPlan.full {
		privLine[id] = true
	}
	for id := range privPlan.excerpt {
		privLine[id] = true
	}

	// --- consolidated notes lines: the agent's OWN memory
	//     index, rendered with the inferred label within its budget share.
	//     Only the owning agent reads its index. -----------------------
	var notesLines strings.Builder
	notesUsed, notesOmitted := renderNoteLines(&notesLines, noteEntries, notesBudget)

	// --- tail offer: what the sections could not use is offered
	//     once more, in the order private, public, notes — excerpts first,
	//     then full text. Deterministic: score order, same pool math.
	pool := leftover(privateBudget, privTokens+privExcerptToks) +
		leftover(publicBudget, pubTokens+pubExcerptToks) +
		leftover(notesBudget, notesUsed)
	notesTailAdded := 0
	var privTailFull, privTailExcerpt, pubTailFull, pubTailExcerpt, notesTailToks int
	if pool > 0 {
		var privE, privF int
		pool, privE, privF = offerTail(&privLines, privPlan.ranking, privLine, pool)
		if s.Rooms != nil {
			// The leftover public tokens are offered inside the rooms that
			// could not use their share, in room order.
			for i := range roomSections {
				rs := &roomSections[i]
				var buf strings.Builder
				var e, f int
				pool, e, f = offerTail(&buf, rs.plan.ranking, rs.lines, pool)
				rs.text += buf.String()
				pubTailExcerpt += e
				pubTailFull += f
			}
		} else {
			var pubE, pubF int
			pool, pubE, pubF = offerTail(&pubLines, pubPlan.ranking, pubLine, pool)
			pubTailFull, pubTailExcerpt = pubF, pubE
		}
		var added int
		pool, added, notesTailToks = offerNoteTail(&notesLines, notesOmitted, pool)
		notesTailAdded = added
		privTailFull, privTailExcerpt = privF, privE
	}
	unspent := pool // net of the tail offer; carryover leftover is added below
	notesOmittedLeft := len(notesOmitted) - notesTailAdded
	privExcerptToks += privTailExcerpt
	privTokens += privTailFull
	pubExcerptToks += pubTailExcerpt
	pubTokens += pubTailFull
	notesUsed += notesTailToks

	// --- carryover section (opt): the agent's OWN
	//     cross-session entries, rendered with the inferred label within
	//     its budget share AND the configured carryover_cap.
	//     Rendered only when the session opted in and there is something
	//     to carry; only the owning agent reads its file.
	//     Not a tail-offer target: it keeps its share and cap.
	var carrySec strings.Builder
	carryUsed := 0
	if carryOn && len(carryEntries) > 0 {
		carryUsed = a.renderCarryover(&carrySec, carryEntries, carryBudget)
	}
	unspent += leftover(carryBudget, carryUsed)

	// --- assemble the final prompt in the documented section order ---------
	var b strings.Builder
	b.WriteString(head.String())
	b.WriteString("## Public conversation (recent)\n")
	if s.Rooms != nil {
		// One subsection per room, in room order; each renders exactly as
		// the single public section does, inside its share of the budget.
		for i := range roomSections {
			rs := &roomSections[i]
			fmt.Fprintf(&b, "### Room %s (members: %s)\n", rs.room, strings.Join(a.markHumans(a.hub.RoomMembers(rs.room)), ", "))
			b.WriteString(rs.text)
			switch {
			case len(rs.cands) == 0:
				b.WriteString("(nothing yet — the session may be opening; you may initiate)\n")
			case len(rs.lines) == 0:
				b.WriteString("(all messages of this room are outside the current budget share)\n")
			}
		}
	} else {
		b.WriteString(pubLines.String())
		if len(pubLine) == 0 {
			b.WriteString("(nothing yet — the session may be opening; you may initiate)\n")
		}
	}
	b.WriteByte('\n')
	b.WriteString("## Your private exchanges\n")
	b.WriteString(privLines.String())
	switch {
	case len(privCands) == 0:
		b.WriteString("(no private messages yet)\n")
	case len(privLine) == 0:
		b.WriteString("(all private messages are outside the current budget share)\n")
	default:
		b.WriteString("These exchanges are private to you. Never quote their text verbatim in the public conversation.\n")
	}
	b.WriteByte('\n')
	b.WriteString("## Your own notes (may be wrong)\n")
	switch {
	case len(noteEntries) == 0:
		b.WriteString("(no notes yet)\n")
	case notesUsed == 0:
		b.WriteString("(no current notes)\n")
	}
	b.WriteString(notesLines.String())
	if notesOmittedLeft > 0 {
		fmt.Fprintf(&b, "(%d older notes are outside the current budget share)\n", notesOmittedLeft)
	}
	b.WriteByte('\n')
	b.WriteString(carrySec.String())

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

	if s.StatsOut != nil {
		s.StatsOut.OverflowTokens += publicDemand - pubTokens
		if s.Rooms != nil {
			cands, selected := 0, 0
			for _, rs := range roomSections {
				cands += len(rs.cands)
				selected += len(rs.lines)
			}
			s.StatsOut.RetrievalCandidates += cands
			s.StatsOut.RetrievalSelected += selected
		} else {
			s.StatsOut.RetrievalCandidates += len(pubCands)
			s.StatsOut.RetrievalSelected += len(pubLine)
		}
		s.StatsOut.OverflowTokens += privateDemand - privTokens
		s.StatsOut.RetrievalCandidates += len(privCands)
		s.StatsOut.RetrievalSelected += len(privPlan.full)
	}

	// --- budget breakdown: the exact numbers of THIS assembly, so
	//     the probe reports where the budget went instead of an estimate.
	if s.BreakdownOut != nil {
		publicByRoom := map[string]SectionBudget(nil)
		if s.Rooms != nil {
			for i := range roomSections {
				rs := &roomSections[i]
				if publicByRoom == nil {
					publicByRoom = map[string]SectionBudget{}
				}
				publicByRoom[rs.room] = SectionBudget{Demand: rs.demand, Allocated: rs.alloc, FullText: rs.full, Excerpt: rs.excerpt, LeftOver: rs.unused()}
			}
		}
		*s.BreakdownOut = PromptBudgetBreakdown{
			TotalTokens:   pb.TotalTokens,
			SystemPrompt:  s.SysTokens,
			FixedSections: EstimateTokens(head.String()),
			NewEvents:     newTokens,
			Remainder:     remainder,
			Private:       SectionBudget{Demand: privateDemand, Allocated: privateBudget, FullText: privTokens, Excerpt: privExcerptToks, LeftOver: leftover(privateBudget, privTokens+privExcerptToks)},
			Public:        SectionBudget{Demand: publicDemand, Allocated: publicBudget, FullText: pubTokens, Excerpt: pubExcerptToks, LeftOver: leftover(publicBudget, pubTokens+pubExcerptToks)},
			PublicByRoom:  publicByRoom,
			Notes:         SectionBudget{Demand: demandNotes, Allocated: notesBudget, FullText: notesUsed, LeftOver: leftover(notesBudget, notesUsed)},
			Carryover:     SectionBudget{Demand: carryDemand, Allocated: carryBudget, FullText: carryUsed, LeftOver: leftover(carryBudget, carryUsed)},
			UnspentTokens: unspent,
		}
	}
	return b.String()
}

// goalConditionSentence renders the goal condition in plain words for
// the prompt section.
func goalConditionSentence(g *types.GoalConfig) string {
	switch {
	case g.Exists:
		return fmt.Sprintf("The session ends when `%s` has any value", g.Key)
	case len(g.OneOf) > 0:
		parts := make([]string, 0, len(g.OneOf))
		for _, v := range g.OneOf {
			parts = append(parts, string(v))
		}
		return fmt.Sprintf("The session ends when `%s` is one of [%s]", g.Key, strings.Join(parts, ", "))
	default:
		return fmt.Sprintf("The session ends when `%s` equals %s", g.Key, string(g.Equals))
	}
}

// leftover returns the tokens of an allocation that neither full text nor
// excerpts used (never negative).
func leftover(alloc, used int) int {
	if l := alloc - used; l > 0 {
		return l
	}
	return 0
}

// offerTail spends pool tokens inside one selection section: marked
// excerpts of candidates that have no line at all (best score first),
// then their full text. Candidates that already have a line are
// never touched; the section budget is NOT a limit here — the pool is the
// limit, which is the point of the tail offer. Returns the remaining pool
// and the tokens spent on excerpts / full text. Deterministic.
func offerTail(buf *strings.Builder, ranked []retrievalCandidate, line map[string]bool, pool int) (int, int, int) {
	excerptToks := 0
	for _, c := range ranked {
		if pool <= 0 {
			break
		}
		if line[c.Event.EventID] {
			continue
		}
		excerpt, ok := excerptLine(c.Event)
		if !ok {
			continue
		}
		labelled := labelLine(types.OriginWitnessed, excerpt)
		toks := EstimateTokens(labelled)
		if toks > pool {
			continue
		}
		buf.WriteString(labelled + "\n")
		line[c.Event.EventID] = true
		pool -= toks
		excerptToks += toks
	}
	fullToks := 0
	for _, c := range ranked {
		if pool <= 0 {
			break
		}
		if line[c.Event.EventID] {
			continue
		}
		labelled := labelLine(types.OriginWitnessed, c.Line)
		toks := EstimateTokens(labelled)
		if toks > pool {
			continue
		}
		buf.WriteString(labelled + "\n")
		line[c.Event.EventID] = true
		pool -= toks
		fullToks += toks
	}
	return pool, excerptToks, fullToks
}

// offerNoteTail spends pool tokens on notes that did not fit their share.
// Returns the remaining pool, how many notes were added and the
// tokens they consumed.
func offerNoteTail(buf *strings.Builder, omitted []types.MemoryEntry, pool int) (int, int, int) {
	added := 0
	used := 0
	for _, e := range omitted {
		if pool <= 0 {
			break
		}
		line := labelLine(types.OriginInferred, "- "+e.Summary+" (note "+e.MemoryID+")")
		toks := EstimateTokens(line)
		if toks > pool {
			continue
		}
		buf.WriteString(line + "\n")
		pool -= toks
		used += toks
		added++
	}
	return pool, added, used
}

// DefaultCarryoverCapTokens is the fallback hard cap on the carryover
// section when a session config has no carryover_cap (carryover share 10%,
// cap 500 tokens). The render honours
// the CONFIGURED cap, and entries render newest first.
const DefaultCarryoverCapTokens = 500

// renderCarryover renders the agent's own cross-session carryover memory.
// Nothing is rendered when there are no entries; the section is bounded
// by min(share, configured cap). Entries render NEWEST FIRST
// so the most recent session survives the cap; the newest entry is never
// skipped — it is truncated to the remaining budget at a word boundary.
// Entries left out are counted in the metrics and noted in the section.
// Returns the tokens the rendered lines consumed (breakdown).
func (a *Agent) renderCarryover(b *strings.Builder, entries []types.CarryoverEntry, budget int) int {
	if len(entries) == 0 {
		return 0
	}
	b.WriteString("## Carryover from previous sessions (may be wrong)\n")
	used := 0
	rendered := 0
	omitted := 0
	for i := len(entries) - 1; i >= 0; i-- { // newest first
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
		// budget at a word boundary. Earlier entries that do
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
// agent's index is read.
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

// renderNoteLines renders the notes that fit the budget and returns the
// tokens they consumed plus the entries left out, in order. The section
// header, placeholders and the omitted-count note are the caller's job
// (the tail offer, appends inside the section).
func renderNoteLines(b *strings.Builder, entries []types.MemoryEntry, budget int) (used int, omitted []types.MemoryEntry) {
	for _, e := range entries {
		line := labelLine(types.OriginInferred, "- "+e.Summary+" (note "+e.MemoryID+")")
		toks := EstimateTokens(line)
		if used+toks > budget {
			omitted = append(omitted, e)
			continue
		}
		used += toks
		b.WriteString(line + "\n")
	}
	return used, omitted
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

// allocateBudgetShares splits the remainder among the four memory
// sections: each takes min(its share, its demand); the
// tokens a section does not need — including the WHOLE carryover share
// when the feature is off or the entries fit below it — are released and
// given to the over-demand sections in the order private, public, notes
// (private first when both compete). Carryover keeps min(share, cap,
// demand); it is not a target of the redistribution. Deterministic for
// the same inputs.
func allocateBudgetShares(pb types.PromptBudgetConfig, remainder, demandPrivate, demandPublic, demandNotes, carryShare, carryDemand int) (priv, pub, notes, carry int) {
	priv = int(pb.PrivateShare * float64(remainder))
	pub = int(pb.PublicShare * float64(remainder))
	notes = int(pb.NotesShare * float64(remainder))
	carry = carryShare
	if carryDemand < carry {
		carry = carryDemand
	}
	released := carryShare - carry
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
	return priv, pub, notes, carry
}

func demandOfCandidates(cands []retrievalCandidate) int {
	total := 0
	for _, c := range cands {
		total += EstimateTokens(c.Line)
	}
	return total
}

// ExcerptChars is the text length of the excerpt fallback.
const ExcerptChars = 240

// excerptMarker marks a rendered excerpt; the recall probe counts it.
const excerptMarker = "[excerpt, full text omitted]"

// renderPlanned writes one section's lines in candidate order: full text
// or marked excerpt, each candidate rendered exactly once.
// Returns the tokens the full-text lines and the excerpt lines consumed.
func renderPlanned(b *strings.Builder, cands []retrievalCandidate, plan coveragePlan) (fullToks, excerptToks int) {
	for _, c := range cands {
		id := c.Event.EventID
		switch {
		case plan.full[id]:
			b.WriteString(labelLine(types.OriginWitnessed, c.Line) + "\n")
			fullToks += EstimateTokens(c.Line)
		case plan.excerpt[id]:
			line, ok := excerptLine(c.Event)
			if !ok {
				continue
			}
			labelled := labelLine(types.OriginWitnessed, line)
			b.WriteString(labelled + "\n")
			excerptToks += EstimateTokens(labelled)
		}
	}
	return fullToks, excerptToks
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
// stream/seq order, skipping echoes of own writes and the control
// plane (lifecycle).
func (a *Agent) newEventEntries(s promptSections) []newEventEntry {
	if s.NoEvents != "" {
		return nil
	}
	var entries []newEventEntry
	for _, stream := range a.cycleStreams(s.Res) {
		for _, ev := range s.Res.Batches[stream] {
			if isEcho(a.id, ev) {
				continue // Echoes of own writes are distinguished by event identity
			}
			if ev.EventType == types.EventLifecycle || types.IsGoalEventType(ev.EventType) {
				continue // control plane, not conversation
			}
			if types.IsWaitEventType(ev.EventType) {
				// A courtesy wait is told only about a disclosed human:
				// for a camouflaged one it would give the person away.
				if line := a.waitEventLine(ev); line != "" {
					entries = append(entries, newEventEntry{ev: ev, line: line})
				}
				continue
			}
			if line := formatEventLine(ev); line != "" {
				entries = append(entries, newEventEntry{ev: ev, line: line})
			}
		}
	}
	return entries
}

// legacyProbePrompt reproduces the pre-memory prompt builder: the flat
// ContextWindow public digest and the post-cursor "new events" section,
// with NO private exchanges section (a received whisper vanished once the
// cursor passed it; a sent whisper was never shown at all). It exists
// only as the recall-probe measurement baseline —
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

// isEcho reports whether an event is an echo of this agent's own write:
// deduplication uses event identity (actor + event ID), never a
// content hash.
func isEcho(agentID string, ev types.Event) bool {
	if ev.EventType == types.EventIntervention {
		return false
	}
	return ev.Actor == agentID
}

// roomSection is one room's subsection of the public conversation: its
// candidates, its share of the public budget, and the rendered lines.
// It renders exactly like the single public section did — coverage
// before depth, scored selection within the share — and the tail offer
// spends the section's leftover pool inside it.
type roomSection struct {
	room    string
	cands   []retrievalCandidate
	alloc   int
	demand  int
	plan    coveragePlan
	full    int
	excerpt int
	text    string // the rendered lines (a strings.Builder is never copied)
	lines   map[string]bool
}

// unused returns the tokens of the room's share that neither full text
// nor excerpts used (never negative).
func (rs *roomSection) unused() int {
	return leftover(rs.alloc, rs.full+rs.excerpt)
}

// splitPublicBudget divides the public conversation share among the
// agent's rooms. The room of the cycle's trigger events gets at least
// half the share; the rest is split by the rooms' unseen activity (the
// events each room produced since the agent's last read), falling back
// to the rooms' demand and then to an even split. Without a trigger
// room the whole share is split by weight. Deterministic: same inputs,
// same allocation, and the parts always sum to the budget.
func splitPublicBudget(rooms []string, budget int, triggerRoom string, activity, demand map[string]int) map[string]int {
	out := map[string]int{}
	if len(rooms) == 0 {
		return out
	}
	if len(rooms) == 1 {
		out[rooms[0]] = budget
		return out
	}
	weight := func(room string) int {
		if w := activity[room]; w > 0 {
			return w
		}
		return demand[room]
	}
	others := rooms
	rest := budget
	if triggerRoom != "" {
		for _, r := range rooms {
			if r == triggerRoom {
				out[r] = budget - budget/2 // at least half
				rest = budget / 2
				break
			}
		}
		others = nil
		for _, r := range rooms {
			if r != triggerRoom {
				others = append(others, r)
			}
		}
	}
	sumW := 0
	for _, r := range others {
		sumW += weight(r)
	}
	given := 0
	if sumW <= 0 {
		// No activity signal: split evenly, remainder in room order.
		base := rest / len(others)
		extra := rest % len(others)
		for i, r := range others {
			g := base
			if i < extra {
				g++
			}
			out[r] = g
			given += g
		}
	} else {
		for _, r := range others {
			g := rest * weight(r) / sumW
			out[r] = g
			given += g
		}
		for _, r := range others {
			if given >= rest {
				break
			}
			out[r]++
			given++
		}
	}
	return out
}

// triggerRoom names the room of the cycle's trigger events (empty when
// no trigger event belongs to a room the agent is in).
func (a *Agent) triggerRoom(triggers []types.Event) string {
	choice := a.hub.ResolveSayRoom(a.id, triggers)
	return choice.Room
}

// roomActivity counts, per room, the events that arrived after the
// agent's last-cycle cursor: the room's unseen activity. Without a read
// result (the probe snapshot) no activity is known and the split falls
// back to demand.
func (a *Agent) roomActivity(s promptSections) map[string]int {
	out := map[string]int{}
	if s.Res == nil {
		return out
	}
	for _, room := range s.Rooms {
		stream := types.StreamPublic
		if room != types.LobbyRoomID {
			stream = types.RoomStream(room)
		}
		cursor, ok := s.Res.Cursors[stream]
		if !ok {
			continue
		}
		n := 0
		for _, ev := range s.RoomEvents[room] {
			if ev.StreamSeq > cursor {
				n++
			}
		}
		out[room] = n
	}
	return out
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

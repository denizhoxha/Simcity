package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"corridor/llm"
	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

// Recall probe: an OFFLINE, observer-side
// measurement tool, not part of a session. For a chosen agent and stream
// position it builds the exact prompt that agent would get, then scores
// deterministically (no LLM required) whether the text of every private
// event the agent received or sent before that position — and every
// public message addressed to the agent by name — is present in the
// prompt. Results are written as an artifact under <session>/artifacts/.
//
// It lives in agents (not world) because prompt assembly is an agents
// responsibility; it reaches durable state only through the world hub's
// authorized interfaces and the privileged observer view.

// ProbeOptions selects what to probe.
type ProbeOptions struct {
	DataDir     string
	SessionID   string
	Personas    map[string]*types.Persona
	Agent       string
	PositionSeq int64       // public stream position; <= 0 means end of session
	Legacy      bool        // score the pre-memory prompt builder baseline
	LLM         llm.Backend // optional: LLM-scored questions (flag-gated)
	// BudgetOverride optionally replaces the session's prompt budget
	// config (observer experiments: e.g. recency-only weights).
	BudgetOverride *types.PromptBudgetConfig
	// TotalTokensOverride changes ONLY the total budget: the shares and
	// weights stay the session's own. Ignored when
	// BudgetOverride is set.
	TotalTokensOverride int
}

// ProbeBreakdown is recall for one event class. Recall counts FULL TEXT
// presence only; events that render only as a marked excerpt
// are counted separately and never in Recall.
type ProbeBreakdown struct {
	Total   int      `json:"total"`
	Present int      `json:"present"`           // full text present
	Excerpt int      `json:"excerpt"`           // present only as a marked excerpt
	Missing []string `json:"missing,omitempty"` // absent entirely
	Recall  float64  `json:"recall"`            // Present / Total (full text)
}

// LLMProbeItem is one optional model-scored question. Class is the LLM
// verdict: correct (the answer reproduces the source), wrong, unknown
// (the model answered UNKNOWN) or error (backend failure). Present is
// the OFFLINE full-text presence check for the same event: an item whose
// source is absent from the prompt is expected to be "unknown", and the
// report counts the agreement between the two.
type LLMProbeItem struct {
	EventID  string `json:"event_id"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Class    string `json:"class"`
	Present  bool   `json:"present"`
}

// LLMProbeCounts reports the four classes plus their agreement with the
// offline presence check.
type LLMProbeCounts struct {
	Items   int `json:"items"`
	Correct int `json:"correct"`
	Wrong   int `json:"wrong"`
	Unknown int `json:"unknown"`
	Error   int `json:"error"`
	// Agreement compares the LLM verdict with VISIBLE: full text, or an
	// excerpt whose text contains the scored first sentence (a
	// first sentence correctly read from an excerpt is an agreement).
	Agreement int `json:"agreement"`
	// FullTextAgreement is the old figure: agreement with FULL-TEXT
	// presence only (an excerpt read correctly counted as a disagreement).
	FullTextAgreement int `json:"fulltext_agreement"`
}

// ProbeReport is the probe artifact (observer-controlled export).
type ProbeReport struct {
	SessionID       string         `json:"session_id"`
	AgentID         string         `json:"agent_id"`
	PositionSeq     int64          `json:"position_seq"`
	Mode            string         `json:"mode"` // "legacy" | "current"
	PromptTokens    int            `json:"prompt_tokens"`
	Received        ProbeBreakdown `json:"received"`
	Sent            ProbeBreakdown `json:"sent"`
	PublicAddressed ProbeBreakdown `json:"public_addressed"`
	// ReceivedAddressed is the received-private subset whose text names the
	// agent: the private counterpart of PublicAddressed. Under a binding
	// budget this is where scored selection shows up.
	ReceivedAddressed ProbeBreakdown `json:"received_addressed"`
	// PublicAddressedByRoom breaks the public-addressed class down per
	// room when the session declares rooms; absent otherwise.
	PublicAddressedByRoom map[string]ProbeBreakdown `json:"public_addressed_by_room,omitempty"`
	LLM                   []LLMProbeItem            `json:"llm,omitempty"`
	LLMCounts             LLMProbeCounts            `json:"llm_counts"`
	GeneratedAt           time.Time                 `json:"generated_at"`
	// Budget is the effective prompt budget the probe measured under
	// (session config, optionally with the observer's total override): the shares and weights are the session's own.
	Budget types.PromptBudgetConfig `json:"budget"`
	// BudgetBreakdown is where the budget actually went in the measured
	// assembly: fixed sections, new events and the four selection
	// sections with demand / allocated / used / left over. Filled by
	// assembleUserPrompt itself, never re-computed. nil in legacy mode.
	BudgetBreakdown *PromptBudgetBreakdown `json:"budget_breakdown,omitempty"`
}

// RunProbe runs the recall probe against an existing session and writes
// the report to <session>/artifacts/recall_probe_<agent>_<mode>.json.
func RunProbe(ctx context.Context, opts ProbeOptions) (*ProbeReport, error) {
	if opts.Agent == "" {
		return nil, fmt.Errorf("agents: probe requires an agent")
	}
	persona, ok := opts.Personas[opts.Agent]
	if !ok {
		return nil, fmt.Errorf("agents: probe agent %q has no persona", opts.Agent)
	}
	hub, _, err := world.BootstrapSession(ctx, world.BootstrapOptions{
		DataDir: opts.DataDir, SessionID: opts.SessionID,
	}, queue.New())
	if err != nil {
		return nil, err
	}
	cfg := RunnerConfig{}
	cfg.withDefaults()
	a := &Agent{id: opts.Agent, persona: persona, hub: hub, cfg: &cfg}

	obs := hub.Observer()
	public, err := obs.AllPublicEvents(ctx)
	if err != nil {
		return nil, err
	}
	recvAll, err := hub.ListEventsAfter(ctx, opts.Agent, types.PrivateStream(opts.Agent), 0, 0)
	if err != nil {
		return nil, err
	}
	sentAll, err := hub.ListEventsAfter(ctx, opts.Agent, types.PrivateSentStream(opts.Agent), 0, 0)
	if err != nil {
		return nil, err
	}

	// Position filter: a public stream position N freezes the view at the
	// moment public event N committed. Events after N (by public seq, and
	// by commit timestamp for the private streams, which have independent
	// sequence counters) are excluded from both the prompt and the
	// scoring population.
	var asOf time.Time
	digest := public
	if opts.PositionSeq > 0 {
		found := false
		for _, ev := range public {
			if ev.StreamSeq == opts.PositionSeq {
				asOf = ev.CreatedAt
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("agents: probe position: public seq %d not found", opts.PositionSeq)
		}
		digest = nil
		for _, ev := range public {
			if ev.StreamSeq <= opts.PositionSeq {
				digest = append(digest, ev)
			}
		}
	}
	before := func(ev types.Event) bool {
		if asOf.IsZero() {
			return true
		}
		return !ev.CreatedAt.After(asOf)
	}
	var recv, sent []types.Event
	for _, ev := range recvAll {
		if before(ev) {
			recv = append(recv, ev)
		}
	}
	for _, ev := range sentAll {
		if before(ev) {
			sent = append(sent, ev)
		}
	}

	// Build the prompt under measurement. The effective budget: the
	// session's own config (or the documented defaults), with the
	// observer's total override patching ONLY the total.
	effBudget := a.promptBudget(nil)
	if opts.BudgetOverride != nil && opts.BudgetOverride.TotalTokens > 0 {
		effBudget = *opts.BudgetOverride
	} else if opts.TotalTokensOverride > 0 {
		effBudget.TotalTokens = opts.TotalTokensOverride
	}
	// Rooms declaration: the probe measures the same per-room prompt the
	// live cycle builds — one subsection per room the agent is in, its
	// events read from the room's stream (observer privilege), frozen at
	// the probe position like the private streams.
	var rooms []string
	roomEvents := map[string][]types.Event{}
	if hub.Config().Rooms != nil && !opts.Legacy {
		rooms = hub.RoomsForAgent(opts.Agent)
		for _, room := range rooms {
			stream := types.StreamPublic
			if room != types.LobbyRoomID {
				stream = types.RoomStream(room)
			}
			evs, rerr := obs.AllEvents(ctx, stream, 0, 0)
			if rerr != nil {
				continue
			}
			for _, ev := range evs {
				if before(ev) {
					roomEvents[room] = append(roomEvents[room], ev)
				}
			}
		}
	}

	var prompt string
	mode := "current"
	var breakdown *PromptBudgetBreakdown
	if opts.Legacy {
		mode = "legacy"
		prompt = a.legacyProbePrompt(digest)
	} else {
		// Relevance query at probe time: the most recent public messages
		// (the current topic) — the probe has no live cycle. With rooms,
		// the topic is the most recent messages of the agent's rooms.
		topicSource := digest
		if rooms != nil {
			topicSource = nil
			for _, room := range rooms {
				topicSource = append(topicSource, roomEvents[room]...)
			}
		}
		var triggers []types.Event
		for i := len(topicSource) - 1; i >= 0 && len(triggers) < 5; i-- {
			if topicSource[i].EventType == types.EventMessage {
				triggers = append(triggers, topicSource[i])
			}
		}
		sysTokens := EstimateTokens(a.systemPrompt())
		breakdown = &PromptBudgetBreakdown{}
		prompt = a.assembleUserPrompt(ctx, promptSections{
			Digest: digest, Rooms: rooms, RoomEvents: roomEvents,
			Recv: recv, Sent: sent,
			NoEvents:     "(none — probe snapshot: cursors at the end of the stream)",
			Budget:       &effBudget,
			Triggers:     triggers,
			SysTokens:    sysTokens,
			BreakdownOut: breakdown,
		})
	}

	report := &ProbeReport{
		SessionID:    hub.SessionID(),
		AgentID:      opts.Agent,
		PositionSeq:  opts.PositionSeq,
		Mode:         mode,
		PromptTokens: EstimateTokens(prompt),
		Received:     scorePrivatePresence(prompt, recv),
		Sent:         scorePrivatePresence(prompt, sent),
		GeneratedAt:  time.Now().UTC(),
		Budget:       effBudget,
	}
	report.BudgetBreakdown = breakdown // Public messages addressed to the agent by name.
	addressedSrc := digest
	if rooms != nil {
		addressedSrc = nil
		for _, room := range rooms {
			addressedSrc = append(addressedSrc, roomEvents[room]...)
		}
	}
	var addressed []types.Event
	for _, ev := range addressedSrc {
		if ev.EventType != types.EventMessage {
			continue
		}
		pl, err := types.DecodeMessage(ev.Payload)
		if err != nil || !namesAgent(pl.Text, opts.Agent) {
			continue
		}
		addressed = append(addressed, ev)
	}
	report.PublicAddressed = scorePrivatePresence(prompt, addressed)
	if rooms != nil {
		report.PublicAddressedByRoom = map[string]ProbeBreakdown{}
		for _, room := range rooms {
			var inRoom []types.Event
			for _, ev := range roomEvents[room] {
				if ev.EventType != types.EventMessage {
					continue
				}
				pl, err := types.DecodeMessage(ev.Payload)
				if err != nil || !namesAgent(pl.Text, opts.Agent) {
					continue
				}
				inRoom = append(inRoom, ev)
			}
			report.PublicAddressedByRoom[room] = scorePrivatePresence(prompt, inRoom)
		}
	}

	// Received private messages whose text names the agent (the private
	// counterpart of the public addressed class).
	var recvAddressed []types.Event
	for _, ev := range recv {
		pl, err := types.DecodePrivateNote(ev.Payload)
		if err != nil || !namesAgent(pl.Text, opts.Agent) {
			continue
		}
		recvAddressed = append(recvAddressed, ev)
	}
	report.ReceivedAddressed = scorePrivatePresence(prompt, recvAddressed)

	if opts.LLM != nil {
		report.LLM, report.LLMCounts = llmProbe(ctx, opts.LLM, prompt, append(append([]types.Event{}, recv...), sent...))
	}

	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("recall_probe_%s_%s.json", sanitizePathComponent(opts.Agent), mode)
	if err := hub.WriteArtifact(ctx, name, data); err != nil {
		return nil, err
	}
	return report, nil
}

func sanitizePathComponent(s string) string {
	return strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(s)
}

// name matching (namesAgent, backed by types.NamesParticipant) lives in names.go and is
// shared with retrieval salience.

// scorePrivatePresence classifies each event: full text present (recall
// numerator), present only as a marked excerpt, or missing.
// Recall keeps its meaning: full text only.
func scorePrivatePresence(prompt string, evs []types.Event) ProbeBreakdown {
	out := ProbeBreakdown{Total: len(evs)}
	if out.Total == 0 {
		return out
	}
	for _, ev := range evs {
		text, ok := eventPayloadText(ev)
		if ok && text != "" && strings.Contains(prompt, text) {
			out.Present++
			continue
		}
		if hasExcerptLine(prompt, ev) {
			out.Excerpt++
			continue
		}
		out.Missing = append(out.Missing, ev.EventID)
	}
	out.Recall = float64(out.Present) / float64(out.Total)
	return out
}

// hasExcerptLine reports whether the prompt carries the marked excerpt
// for this event: the excerpt marker within the window right after the
// event's stream+seq+actor reference. The window (not a single line) is
// used because message text can contain raw newlines, so the marker may
// sit on a later physical line than the reference.
func hasExcerptLine(prompt string, ev types.Event) bool {
	key := fmt.Sprintf("[%s#%d] %s", ev.StreamID, ev.StreamSeq, ev.Actor)
	// The excerpt is capped at ExcerptChars runes plus the header and the
	// marker; allow generous room for multi-byte runes.
	const window = 2048
	from := 0
	for {
		i := strings.Index(prompt[from:], key)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(key) + window
		if end > len(prompt) {
			end = len(prompt)
		}
		if strings.Contains(prompt[i:end], excerptMarker) {
			return true
		}
		from = i + len(key)
	}
}

// llmProbe asks the model one question per private event. The question
// identifies the message by the stream+sequence reference the prompt line
// already shows (an agent may have written several), and asks for the
// FIRST SENTENCE only. Scoring compares normalised text (lower-case,
// whitespace collapsed, quotes unified) of the answer against the first
// 150 characters of the source; an UNKNOWN answer is its own class, a
// backend failure an error. The four classes plus their agreement with
// the offline full-text presence check are reported.
func llmProbe(ctx context.Context, backend llm.Backend, prompt string, evs []types.Event) ([]LLMProbeItem, LLMProbeCounts) {
	var out []LLMProbeItem
	counts := LLMProbeCounts{}
	sorted := append([]types.Event(nil), evs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].StreamID != sorted[j].StreamID {
			return sorted[i].StreamID < sorted[j].StreamID
		}
		return sorted[i].StreamSeq < sorted[j].StreamSeq
	})
	for _, ev := range sorted {
		var text, question string
		ref := fmt.Sprintf("%s#%d", ev.StreamID, ev.StreamSeq)
		switch {
		case ev.EventType == types.EventPrivateNote, ev.EventType == types.EventPrivateWhisper:
			pl, err := types.DecodePrivateNote(ev.Payload)
			if err != nil {
				continue
			}
			text = pl.Text
			question = fmt.Sprintf("In the event [%s] of your private stream, what did %s write to you? Reply with ONLY the first sentence of that message.", ref, ev.Actor)
		case ev.EventType == types.EventPrivateNoteSent, ev.EventType == types.EventPrivateWhisperSent:
			pl, err := types.DecodePrivateSent(ev.Payload)
			if err != nil {
				continue
			}
			text = pl.Text
			question = fmt.Sprintf("In the event [%s] of the stream where you wrote, what did YOU write to %s? Reply with ONLY the first sentence of that message.", ref, pl.To)
		default:
			continue
		}
		user := "Agent context:\n" + prompt + "\n\nQuestion: " + question
		item := LLMProbeItem{EventID: ev.EventID, Question: question}
		res, err := backend.Complete(ctx, "You are scoring an agent's memory. Answer with only the exact text requested; if the context does not contain the answer, reply UNKNOWN.", user)
		if err != nil {
			item.Class = "error"
			item.Answer = "ERROR: " + err.Error()
			counts.Error++
		} else {
			item.Answer = strings.TrimSpace(res.Content)
			item.Class = classifyProbeAnswer(item.Answer, text)
			switch item.Class {
			case "correct":
				counts.Correct++
			case "wrong":
				counts.Wrong++
			default:
				counts.Unknown++
			}
		}
		item.Present = strings.Contains(prompt, text)
		if (item.Present && item.Class == "correct") || (!item.Present && item.Class == "unknown") {
			counts.FullTextAgreement++
		}
		// Agreement is judged against VISIBLE — full text or an
		// excerpt whose text contains the scored first sentence.
		visible := item.Present || excerptVisible(prompt, ev, probeAnswerTarget(text))
		if (visible && item.Class == "correct") || (!visible && item.Class == "unknown") {
			counts.Agreement++
		}
		counts.Items++
		out = append(out, item)
	}
	return out, counts
}

// probeAnswerTarget is the deterministic scoring target of one source
// message: the first sentence when it ends before character 150,
// otherwise the first 150 characters — normalised.
func probeAnswerTarget(source string) string {
	want := normalizeProbeText(source)
	if i := strings.Index(want, ". "); i >= 0 && i < 150 {
		want = want[:i+1] // a first sentence shorter than the cap
	}
	if r := []rune(want); len(r) > 150 {
		want = string(r[:150])
	}
	return want
}

// classifyProbeAnswer is the deterministic scoring: normalised answer vs
// the source's opening.
func classifyProbeAnswer(answer, source string) string {
	norm := normalizeProbeText(answer)
	if strings.HasPrefix(norm, "unknown") && len(norm) <= 12 {
		return "unknown"
	}
	want := probeAnswerTarget(source)
	if want != "" && strings.Contains(norm, want) {
		return "correct"
	}
	return "wrong"
}

// excerptVisible reports whether the prompt carries a marked excerpt of
// this event whose text contains the scored target sentence: the
// text between the event reference and the excerpt marker, normalised.
func excerptVisible(prompt string, ev types.Event, target string) bool {
	if target == "" {
		return false
	}
	key := fmt.Sprintf("[%s#%d] %s", ev.StreamID, ev.StreamSeq, ev.Actor)
	const window = 2048
	normTarget := normalizeProbeText(target)
	from := 0
	for {
		i := strings.Index(prompt[from:], key)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(key) + window
		if end > len(prompt) {
			end = len(prompt)
		}
		seg := prompt[i:end]
		if m := strings.Index(seg, excerptMarker); m >= 0 {
			if c := strings.Index(seg, ": "); c >= 0 && c < m {
				return strings.Contains(normalizeProbeText(seg[c+2:m]), normTarget)
			}
			return false
		}
		from = i + len(key)
	}
}

// normalizeProbeText lower-cases, unifies quote characters and collapses
// whitespace.
func normalizeProbeText(s string) string {
	r := strings.NewReplacer("\u201c", "\"", "\u201d", "\"", "\u2018", "'", "\u2019", "'")
	s = r.Replace(s)
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

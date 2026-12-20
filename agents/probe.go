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

// Recall probe (design v2 section 6, spec Q2): an OFFLINE, observer-side
// measurement tool, not part of a session. For a chosen agent and stream
// position it builds the exact prompt that agent would get, then scores
// deterministically (no LLM required) whether the text of every private
// event the agent received or sent before that position — and every
// public message addressed to the agent by name — is present in the
// prompt. Results are written as an artifact under <session>/artifacts/.
//
// It lives in agents (not world) because prompt assembly is an agents
// responsibility; it reaches durable state only through the world hub's
// authorized interfaces (R2.7) and the privileged observer view.

// ProbeOptions selects what to probe.
type ProbeOptions struct {
	DataDir     string
	SessionID   string
	Personas    map[string]*types.Persona
	Agent       string
	PositionSeq int64       // public stream position; <= 0 means end of session
	Legacy      bool        // score the pre-STEP-1 prompt builder baseline
	LLM         llm.Backend // optional: LLM-scored questions (flag-gated)
	// BudgetOverride optionally replaces the session's prompt budget
	// config (observer experiments: e.g. recency-only weights).
	BudgetOverride *types.PromptBudgetConfig
}

// ProbeBreakdown is recall for one event class.
type ProbeBreakdown struct {
	Total   int      `json:"total"`
	Present int      `json:"present"`
	Recall  float64  `json:"recall"`
	Missing []string `json:"missing,omitempty"` // event IDs whose text is absent
}

// LLMProbeItem is one optional model-scored question.
type LLMProbeItem struct {
	EventID  string `json:"event_id"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Present  bool   `json:"present"`
}

// ProbeReport is the probe artifact (R5.1 observer-controlled export).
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
	// budget this is where M1 selection shows up (the design's claim).
	ReceivedAddressed ProbeBreakdown `json:"received_addressed"`
	LLM               []LLMProbeItem `json:"llm,omitempty"`
	GeneratedAt       time.Time      `json:"generated_at"`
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

	// Build the prompt under measurement.
	var prompt string
	mode := "current"
	if opts.Legacy {
		mode = "legacy"
		prompt = a.legacyProbePrompt(digest)
	} else {
		// Relevance query at probe time: the most recent public messages
		// (the current topic) — the probe has no live cycle.
		var triggers []types.Event
		for i := len(digest) - 1; i >= 0 && len(triggers) < 5; i-- {
			if digest[i].EventType == types.EventMessage {
				triggers = append(triggers, digest[i])
			}
		}
		sysTokens := EstimateTokens(a.systemPrompt())
		prompt = a.assembleUserPrompt(ctx, promptSections{
			Digest: digest, Recv: recv, Sent: sent,
			NoEvents:  "(none — probe snapshot: cursors at the end of the stream)",
			Budget:    opts.BudgetOverride,
			Triggers:  triggers,
			SysTokens: sysTokens,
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
	}
	// Public messages addressed to the agent by name.
	var addressed []types.Event
	for _, ev := range digest {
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
		report.LLM = llmProbe(ctx, opts.LLM, prompt, append(append([]types.Event{}, recv...), sent...))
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

// namesAgent reports whether text mentions the agent by name: either the
// full persona name, or any whitespace-separated token of it (a first or
// last name) appearing as a standalone word. Corridor dialogue typically
// addresses agents by a single name ("Andreas —"), so matching only the
// full name would score a realistic session 0/0 on the addressed classes.
func namesAgent(text, agentName string) bool {
	if agentName == "" || text == "" {
		return false
	}
	if strings.Contains(text, agentName) {
		return true
	}
	for _, tok := range strings.Fields(agentName) {
		if wordContains(text, tok) {
			return true
		}
	}
	return false
}

// wordContains reports whether text contains tok as a standalone word:
// every occurrence must be bounded by the start/end of text or a
// non-name byte, so a name embedded inside a longer word does not match.
func wordContains(text, tok string) bool {
	if tok == "" {
		return false
	}
	for offset := 0; ; {
		rel := strings.Index(text[offset:], tok)
		if rel < 0 {
			return false
		}
		i := offset + rel
		j := i + len(tok)
		leftOK := i == 0 || !isNameByte(text[i-1])
		rightOK := j == len(text) || !isNameByte(text[j])
		if leftOK && rightOK {
			return true
		}
		offset = i + 1
	}
}

// isNameByte reports whether b can be part of a name word (ASCII letter,
// digit, hyphen or apostrophe); anything else is a word boundary.
func isNameByte(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	case b == '-' || b == '\'':
		return true
	}
	return false
}

// scorePrivatePresence checks, for each event, whether its text is
// present verbatim in the prompt. recall = present / total.
func scorePrivatePresence(prompt string, evs []types.Event) ProbeBreakdown {
	out := ProbeBreakdown{Total: len(evs)}
	if out.Total == 0 {
		return out
	}
	for _, ev := range evs {
		text := ""
		switch {
		case ev.EventType == types.EventPrivateNote, ev.EventType == types.EventPrivateWhisper:
			pl, err := types.DecodePrivateNote(ev.Payload)
			if err == nil {
				text = pl.Text
			}
		case ev.EventType == types.EventPrivateNoteSent, ev.EventType == types.EventPrivateWhisperSent:
			pl, err := types.DecodePrivateSent(ev.Payload)
			if err == nil {
				text = pl.Text
			}
		case ev.EventType == types.EventMessage:
			pl, err := types.DecodeMessage(ev.Payload)
			if err == nil {
				text = pl.Text
			}
		}
		if text != "" && strings.Contains(prompt, text) {
			out.Present++
		} else {
			out.Missing = append(out.Missing, ev.EventID)
		}
	}
	out.Recall = float64(out.Present) / float64(out.Total)
	return out
}

// llmProbe asks the model questions whose answers are single source
// events and compares (optional LLM scoring, behind the probe flag).
func llmProbe(ctx context.Context, backend llm.Backend, prompt string, evs []types.Event) []LLMProbeItem {
	var out []LLMProbeItem
	sorted := append([]types.Event(nil), evs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].StreamID != sorted[j].StreamID {
			return sorted[i].StreamID < sorted[j].StreamID
		}
		return sorted[i].StreamSeq < sorted[j].StreamSeq
	})
	for _, ev := range sorted {
		var text, question string
		switch {
		case ev.EventType == types.EventPrivateNote, ev.EventType == types.EventPrivateWhisper:
			pl, err := types.DecodePrivateNote(ev.Payload)
			if err != nil {
				continue
			}
			text = pl.Text
			question = fmt.Sprintf("What did %s tell you privately? Reply with ONLY the message text.", ev.Actor)
		case ev.EventType == types.EventPrivateNoteSent, ev.EventType == types.EventPrivateWhisperSent:
			pl, err := types.DecodePrivateSent(ev.Payload)
			if err != nil {
				continue
			}
			text = pl.Text
			question = fmt.Sprintf("What did YOU privately tell %s? Reply with ONLY the message text.", pl.To)
		default:
			continue
		}
		user := "Agent context:\n" + prompt + "\n\nQuestion: " + question
		res, err := backend.Complete(ctx, "You are scoring an agent's memory. Answer with only the exact text requested; if the context does not contain the answer, reply UNKNOWN.", user)
		item := LLMProbeItem{EventID: ev.EventID, Question: question}
		if err == nil {
			item.Answer = strings.TrimSpace(res.Content)
			item.Present = strings.Contains(item.Answer, text)
		} else {
			item.Answer = "ERROR: " + err.Error()
		}
		out = append(out, item)
	}
	return out
}

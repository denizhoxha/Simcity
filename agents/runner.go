// Package agents hosts the runner goroutines: wake -> read -> decide ->
// act. Agents depend on world, llm, queue and types; they NEVER
// touch storage directly — all durable reads/writes go through the
// world module's explicit interfaces.
//
// There is no world tick and no central scheduler: agents run
// autonomous loops driven by in-process wake-up signals, durable-event
// reads after persisted cursors, agent-controlled sleeps and startup
// reconciliation.
package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"corridor/inbox"
	"corridor/llm"
	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

// PromptVersion and ConfigVersion identify the prompt/config generation
// for decision records and recovery.
const (
	PromptVersion = "corridor-prompt-v1"
	ConfigVersion = "corridor-config-v1"
)

// DefaultEndPassTimeout bounds one agent's session-end consolidation
// pass.
const DefaultEndPassTimeout = 120 * time.Second

// EndPassReserve is the automatic session-end pass reserve:
// one call per agent, two when carryover is on (consolidation
// plus distillation) — but never more than a quarter of the session
// call budget (rounded down, minimum 1 when a limit is set), so a small
// session keeps most of its budget for decisions. When the cap binds,
// agents are served in a fixed order and the rest are counted as
// end_pass_skipped_budget. maxLLMCalls <= 0 means no cap: the reserve
// is the uncapped base (callers only set a reserve when a cap exists).
func EndPassReserve(nAgents int, carryover bool, maxLLMCalls int) int {
	base := nAgents
	if carryover {
		base *= 2
	}
	if maxLLMCalls <= 0 {
		return base
	}
	cap := maxLLMCalls / 4
	if cap < 1 {
		cap = 1
	}
	if base < cap {
		return base
	}
	return cap
}

// DefaultPromptBudget is the prompt budget / retrieval scoring default:
// the shares are a starting guess to be tuned
// with the recall probe, recorded in the session config at creation.
// The total is 16000: on the measured
// 7-agent session 8000 left most addressed public messages as excerpts,
// 16000 renders nearly everything as full text. A session keeps the
// total recorded in its own config; only new sessions (and configs
// written before the budget existed) get this default.
func DefaultPromptBudget() types.PromptBudgetConfig {
	return types.PromptBudgetConfig{
		TotalTokens:         16000,
		PrivateShare:        0.30,
		PublicShare:         0.45,
		NotesShare:          0.15,
		CarryoverShare:      0.10,
		CarryoverCap:        500,
		WRecency:            1.0,
		WRelevance:          2.0,
		WSalience:           1.0,
		RecencyTau:          20,
		ConsolidateAbove:    1500,
		ConsolidateMaxInput: 4000,
	}
}

// RunnerConfig configures a Runner (the session host).
type RunnerConfig struct {
	DataDir        string
	SessionID      string // empty -> create a new session
	Topic          string
	Personas       map[string]*types.Persona // loaded by the composition root
	Backends       map[string]llm.Backend    // injected backends (tests/dry runs); nil -> OpenAI-compatible
	LLM            llm.Config
	ConflictPolicy string // "lww" (default) | "reject"
	PrivateChannel bool   // enable the note action (private channel)
	// Carryover opts the session into cross-session agent memory
	// (off by default); recorded in session.json for a NEW
	// session together with the starting file version per agent.
	Carryover     bool
	Budgets       types.Budgets // session execution budgets
	Subscriptions map[string][]string
	ModelSettings map[string]types.ModelSettings

	MaxRepairAttempts      int // bounded repair on invalid output; default 3
	MaxConsecutiveFailures int // -> agent FAILED; default 3
	ContextWindow          int // legacy public transcript digest size; still accepted for old configs, the public section is budget-driven now
	RetryBackoff           time.Duration
	// FallbackBackoffCap caps the delayed self-wake after a fallback
	// wait: the delay starts at RetryBackoff and doubles per
	// consecutive fallback, up to this cap. Zero -> 60s.
	FallbackBackoffCap time.Duration
	SkipLLMCheck       bool // skip the endpoint reachability diagnostic
	// PromptBudget is the prompt budget / retrieval scoring config for a
	// NEW session (recorded in session.json); zero -> DefaultPromptBudget.
	// On resume the durable session config is authoritative.
	PromptBudget types.PromptBudgetConfig

	// EndPassReserve sizes the session-end consolidation reserve:
	// nil = automatic (EndPassReserve: one call
	// per agent, two with carryover on, but never more than
	// a quarter of MaxLLMCalls), 0 = off, N = reserve N calls.
	// Only the end pass may use the reserve; the total never exceeds
	// MaxLLMCalls.
	EndPassReserve *int
	// EndPassTimeout bounds ONE agent's session-end consolidation pass;
	// a timeout is counted and does not block the other
	// agents. Zero -> DefaultEndPassTimeout.
	EndPassTimeout time.Duration

	// Goal is the optional goal-based ending condition:
	// nil = no goal (the session behaves exactly as before). Unresolved;
	// it is resolved against the agent list for a NEW session. On resume
	// the durable session config is authoritative and this is ignored.
	Goal *types.GoalInput

	// Rooms is the static room declaration for a NEW session; nil =
	// one shared room (the lobby) with every agent a member. On resume
	// the durable declaration is authoritative and this is ignored.
	Rooms *types.RoomsConfig

	// Humans are the human seats of a NEW session: participants that are
	// people and act through the session inbox. On resume the durable
	// session config is authoritative and this is ignored.
	Humans []types.HumanSeat

	// FaultHook is a test seam for crash-recovery tests:
	// it is invoked at lifecycle points; returning an error simulates a
	// crash at that point. Production code never sets it.
	FaultHook func(point string) error
}

func (c *RunnerConfig) withDefaults() {
	if c.MaxRepairAttempts <= 0 {
		c.MaxRepairAttempts = 3
	}
	if c.MaxConsecutiveFailures <= 0 {
		c.MaxConsecutiveFailures = 3
	}
	if c.ContextWindow <= 0 {
		c.ContextWindow = 80
	}
	if c.PromptBudget.TotalTokens <= 0 {
		c.PromptBudget = DefaultPromptBudget()
	}
	if c.RetryBackoff <= 0 {
		c.RetryBackoff = 250 * time.Millisecond
	}
	if c.FallbackBackoffCap <= 0 {
		c.FallbackBackoffCap = 60 * time.Second
	}
	if c.EndPassTimeout <= 0 {
		c.EndPassTimeout = DefaultEndPassTimeout
	}
	if c.DataDir == "" {
		c.DataDir = "corridor-data"
	}
}

// Runner hosts one session: the hub, the wake-up queues and all agent
// goroutines (one binary, one process).
type Runner struct {
	cfg     RunnerConfig
	hub     *world.Hub
	q       queue.Queue
	agents  []*Agent
	created bool

	runCtx context.Context
	cancel context.CancelFunc

	endCh     chan struct{}
	endMu     sync.Mutex
	endClosed bool
	endReason string // why the session is ending; finalized in Run
	mu        sync.Mutex
	wg        sync.WaitGroup
	crash     error

	// Goal-based ending: the watcher observes a reached
	// goal, runs the optional closing turns and requests the end.
	goalMu         sync.Mutex
	goalHandled    bool
	closingMu      sync.Mutex
	closingActive  bool
	closingPending map[string]bool
	closingDrain   chan struct{} // buffered 1: the last closing cycle signals it
}

// NewRunner loads personas, bootstraps (or resumes) the session, wires
// modules and runs startup diagnostics (fail fast with a clear error
// if the data directory or LLM endpoint is unavailable).
func NewRunner(ctx context.Context, cfg RunnerConfig) (*Runner, error) {
	cfg.withDefaults()
	if len(cfg.Personas) == 0 {
		return nil, errors.New("agents: no personas configured")
	}
	names := make([]string, 0, len(cfg.Personas))
	for n := range cfg.Personas {
		names = append(names, n)
	}
	sort.Strings(names)

	q := queue.New()
	opts := world.BootstrapOptions{
		DataDir:        cfg.DataDir,
		SessionID:      cfg.SessionID,
		Topic:          cfg.Topic,
		Agents:         names,
		ConflictPolicy: cfg.ConflictPolicy,
		PrivateChannel: cfg.PrivateChannel,
		Carryover:      cfg.Carryover,
		Budgets:        cfg.Budgets,
		Subscriptions:  cfg.Subscriptions,
		ModelSettings:  cfg.ModelSettings,
		PromptVersion:  PromptVersion,
		PromptBudget:   cfg.PromptBudget,
		Goal:           cfg.Goal,
		Rooms:          cfg.Rooms,
		Humans:         cfg.Humans,
	}
	// On resume, the durable session config is authoritative; these options
	// only apply to a newly created session.
	hub, created, err := world.BootstrapSession(ctx, opts, q)
	if err != nil {
		return nil, err
	}

	// Goal-based ending: startup log — the resolved goal
	// in one line, the flags-ignored note on resume, and the
	// warning when a goal is set with no cap of any kind.
	if !created && cfg.Goal != nil {
		log.Printf("corridor: session %s resumed; the stored goal is authoritative — goal flags are ignored", hub.SessionID())
	}

	// Rooms: the stored declaration is authoritative on resume, and
	// every room is logged once with its member count.
	if !created && cfg.Rooms != nil {
		log.Printf("corridor: session %s resumed; the stored rooms are authoritative — the rooms file is ignored", hub.SessionID())
	}
	for _, seat := range hub.Humans() {
		log.Printf("corridor: session %s human seat %s (%s, courtesy wait %s); inbox %s",
			hub.SessionID(), seat.Name, seat.Disclosure, seat.Wait(), inbox.Dir(hub.SessionDir(), seat.Name))
	}
	for _, roomID := range hub.RoomIDs() {
		log.Printf("corridor: session %s room %s: %d members", hub.SessionID(), roomID, len(hub.RoomMembers(roomID)))
	}
	if goal := hub.Config().Goal; goal != nil {
		log.Printf("corridor: session %s goal: %s", hub.SessionID(), goalSummary(goal))
		b := hub.Config().Budgets
		if b.MaxLLMCalls <= 0 && b.MaxTokens <= 0 && b.MaxCostUSD <= 0 && b.MaxWallClockSec <= 0 {
			log.Printf("corridor: WARNING session %s has a goal and no budget cap: if the agents never reach the goal, nothing stops the run", hub.SessionID())
		}
	}

	// Session-end pass reserve: decision
	// calls stop early when a call budget is set, and only the end pass
	// may use the reserve. Configurable; 0 turns it off. Run-level,
	// never persisted in session.json.
	if cfg.EndPassReserve != nil {
		hub.SetEndPassReserve(*cfg.EndPassReserve)
	} else if cfg.Budgets.MaxLLMCalls > 0 {
		// The automatic reserve never takes more than a quarter of
		// the call budget — a small session must not lose most of its
		// decisions to the end pass. When the cap binds, agents are
		// served in a fixed (name) order and the rest are counted as
		// end_pass_skipped_budget.
		reserve := EndPassReserve(len(names), hub.CarryoverEnabled(), cfg.Budgets.MaxLLMCalls)
		hub.SetEndPassReserve(reserve)
		log.Printf("corridor: session %s end-pass reserve: %d of %d max LLM calls reserved; %d remain for decision calls",
			hub.SessionID(), reserve, cfg.Budgets.MaxLLMCalls, cfg.Budgets.MaxLLMCalls-reserve)
	}

	// Startup diagnostics.
	if cfg.Backends == nil && !cfg.SkipLLMCheck {
		if err := llm.Reachable(cfg.LLM, 5*time.Second); err != nil {
			return nil, fmt.Errorf("agents: startup diagnostic failed: %w", err)
		}
	}

	runCtx, cancel := context.WithCancel(context.Background())
	r := &Runner{
		cfg:          cfg,
		hub:          hub,
		q:            q,
		created:      created,
		runCtx:       runCtx,
		cancel:       cancel,
		endCh:        make(chan struct{}),
		closingDrain: make(chan struct{}, 1),
	}

	for _, name := range names {
		persona := cfg.Personas[name]
		backend, err := r.backendFor(name, persona)
		if err != nil {
			cancel()
			return nil, err
		}
		a := &Agent{
			id:      name,
			persona: persona,
			hub:     hub,
			q:       q,
			aq:      q.Agent(name),
			backend: backend,
			cfg:     &cfg,
			runner:  r,
			state:   types.AgentActive,
		}
		r.agents = append(r.agents, a)
	}
	return r, nil
}

func (r *Runner) backendFor(name string, persona *types.Persona) (llm.Backend, error) {
	if b, ok := r.cfg.Backends[name]; ok && b != nil {
		return b, nil
	}
	cfg := r.cfg.LLM
	if ms, ok := r.cfg.ModelSettings[name]; ok {
		if ms.Model != "" {
			cfg.Model = ms.Model
		}
		if ms.Temperature > 0 {
			cfg.Temperature = ms.Temperature
		}
	}
	if cfg.BaseURL == "" {
		return nil, fmt.Errorf("agents: no backend for %q and no LLM base URL configured", name)
	}
	return llm.NewOpenAI(cfg), nil
}

// Hub exposes the session hub (for the composition root's metrics/report
// wiring and observer exports).
func (r *Runner) Hub() *world.Hub { return r.hub }

// SessionID returns the session identifier.
func (r *Runner) SessionID() string { return r.hub.SessionID() }

// Created reports whether this run created a new session (vs resumed).
func (r *Runner) Created() bool { return r.created }

// Run starts all agent goroutines and blocks until the session completes,
// a crash is simulated, or ctx is cancelled (graceful shutdown:
// in-flight cycles are persisted for recovery, never silently lost).
func (r *Runner) Run(ctx context.Context) error {
	// Kickoff: a new session wakes every agent once so they may initiate
	// autonomously without any world tick. A resumed session
	// relies on reconciliation and persisted lifecycle state.
	if r.created {
		for _, a := range r.agents {
			r.q.Mark(queue.WakeSignal{AgentID: a.id, Reason: queue.ReasonSessionStart})
		}
	} else {
		if err := r.hub.Reconcile(r.runCtx); err != nil {
			return fmt.Errorf("agents: reconciliation failed: %w", err)
		}
	}

	// All WaitGroup Adds must happen-before the Wait goroutine starts
	// (WaitGroup contract): add first, then wait.
	for range r.agents {
		r.wg.Add(1)
	}
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()

	for _, a := range r.agents {
		go r.agentLoop(r.runCtx, a)
	}

	// Human seats: one inbox watcher each, and the courtesy-wait clock.
	// Both stop when Run returns.
	humanCtx, stopHumans := context.WithCancel(r.runCtx)
	defer stopHumans()
	if humans := r.hub.Humans(); len(humans) > 0 {
		for _, seat := range humans {
			w := inbox.New(r.hub, seat.Name)
			go func() {
				if err := w.Run(humanCtx); err != nil {
					log.Printf("corridor: session %s inbox %s: %v", r.hub.SessionID(), seat.Name, err)
					r.hub.RecordProcessError()
				}
			}()
		}
		go func() {
			t := time.NewTicker(250 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-humanCtx.Done():
					return
				case now := <-t.C:
					r.hub.CloseExpiredWaits(humanCtx, now)
				}
			}
		}()
	}

	// Goal watcher: observes the reached goal and runs
	// the ending sequence (closing turns, then requestEnd). A resumed
	// session with a stored goal that already holds goes straight to the
	// end — closing turns are never repeated across restarts.
	go r.watchGoal()

	// Monitor: session completion conditions and crash detection.
	monDone := make(chan struct{})
	go func() {
		defer close(monDone)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-r.endCh:
				return
			case <-ticker.C:
				if r.hasCrash() {
					r.cancel()
					return
				}
				if r.allAgentsDone() {
					r.requestEnd(context.Background(), "all agents stopped")
					return
				}
			}
		}
	}()

	select {
	case <-done:
	case <-r.endCh:
		// Session ended: agents observe endCh and exit; give them a grace
		// period to drain, then proceed (durable state is always current).
		select {
		case <-done:
		case <-time.After(15 * time.Second):
		}
	case <-ctx.Done():
		// Graceful shutdown: stop scheduling new work; agents finish
		// or persist their in-flight cycle for recovery. The session stays
		// resumable from durable progress.
		r.cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
		}
		r.q.Close()
		return nil
	}
	r.q.Close()
	// Session-end ordering: metrics are
	// written, then ONE bounded consolidation pass per non-FAILED agent,
	// then metrics are written AGAIN so the artifact shows what the pass
	// did, and only then is the session marked terminal — and
	// only when an end was actually requested (all agents done or an
	// explicit request). A crash or graceful shutdown leaves the session
	// resumable and skips both; a plain agent-exit without an end request
	// keeps the old resumable semantics.
	r.writeMetricsArtifact(context.Background())

	if err := r.crashErr(); err != nil {
		return fmt.Errorf("agents: simulated crash: %w", err)
	}
	if ctx.Err() != nil || !r.endRequested() {
		return nil
	}
	r.runEndConsolidation(context.Background())
	r.writeMetricsArtifact(context.Background())
	r.finalizeSession(context.Background())
	return nil
}

// endRequested reports whether an end was requested (requestEnd fired).
func (r *Runner) endRequested() bool {
	r.endMu.Lock()
	defer r.endMu.Unlock()
	return r.endClosed
}

// runEndConsolidation runs the session-end consolidation pass: one
// bounded pass per agent that is not FAILED (a STOPPED agent
// still gets the pass; it is a runner-level memory operation, not an
// agent cycle), each bounded in time, then — for opt-in sessions —
// one carryover entry per agent. Every outcome is counted in the metrics
// and logged; a consolidation failure never skips the carryover write
// (carryover needs no model call).
func (r *Runner) runEndConsolidation(ctx context.Context) {
	states := r.hub.AgentStates()
	for _, a := range r.agents {
		if st, ok := states[a.id]; ok && st == types.AgentFailed {
			continue // FAILED never resumes consolidation
		}
		outcome := r.runAgentEndPass(ctx, a)
		r.hub.RecordEndPassOutcome(outcome)
		log.Printf("corridor: session %s end pass %s: %s", r.hub.SessionID(), a.id, outcome)
		if r.hub.CarryoverEnabled() {
			// The carryover write is bounded in its own window and never
			// skipped by the consolidation outcome (/#8): the
			// distillation uses the end-pass reserve; refusal, failure or
			// timeout falls back to the newest current note.
			carryCtx, cancel := context.WithTimeout(ctx, r.cfg.EndPassTimeout)
			err := r.writeCarryover(carryCtx, a)
			cancel()
			if err != nil {
				r.hub.RecordProcessError()
			}
		}
	}
}

// runAgentEndPass runs one agent's end-of-session consolidation pass with
// the configured per-agent timeout and returns the outcome name for the
// metrics. The pass may use the end-pass reserve; if any budget refuses
// it, the pass is skipped and counted (never silent).
func (r *Runner) runAgentEndPass(ctx context.Context, a *Agent) string {
	passCtx, cancel := context.WithTimeout(ctx, r.cfg.EndPassTimeout)
	defer cancel()
	outcome, err := a.consolidateOverflow(passCtx, true)
	if passCtx.Err() != nil {
		return "timeout"
	}
	if err != nil {
		r.hub.RecordProcessError()
		return "failed"
	}
	return outcome.String()
}

// writeCarryover writes ONE carryover entry per agent covering the whole
// session: a distillation call over the agent's
// current notes when it is affordable, otherwise the newest current note
// as fallback — cut to the length cap only if it was written before the
// cap existed. Existing carryover files are only appended to, never
// rewritten. No memory entry -> nothing to carry over.
func (r *Runner) writeCarryover(ctx context.Context, a *Agent) error {
	current, _, err := a.currentNotes(ctx)
	if err != nil {
		return err
	}
	if len(current) == 0 {
		return nil
	}
	if entry, outcome, derr := a.distillCarryover(ctx); derr == nil && outcome == carryoverDistilled {
		if aerr := r.hub.AppendCarryover(ctx, a.id, entry); aerr != nil {
			return aerr
		}
		r.hub.RecordCarryoverPath(true)
		log.Printf("corridor: session %s carryover %s: distilled", r.hub.SessionID(), a.id)
		return nil
	}
	// Fallback: the newest current note (current[] is newest-first).
	src := current[0]
	summary := src.Summary
	if n := utf8.RuneCountInString(summary); n > MaxNoteSummaryChars {
		// Legacy note written before the cap existed: cut it so the
		// entry can render at the carryover cap.
		summary = cutSummaryToRunes(summary, MaxNoteSummaryChars-4)
	}
	if err := r.hub.AppendCarryover(ctx, a.id, types.CarryoverEntry{
		MemoryID:   types.NewMemoryID(),
		SessionID:  r.hub.SessionID(),
		Kind:       types.CarryoverLesson,
		Origin:     types.OriginInferred,
		Summary:    summary,
		Provenance: src.Provenance,
		CreatedAt:  time.Now().UTC(),
	}); err != nil {
		return err
	}
	r.hub.RecordCarryoverPath(false)
	log.Printf("corridor: session %s carryover %s: fallback (newest note)", r.hub.SessionID(), a.id)
	return nil
}

// lastSpaceIndex returns the index of the last space in r, or -1.
func lastSpaceIndex(r []rune) int {
	for i := len(r) - 1; i >= 0; i-- {
		if r[i] == ' ' {
			return i
		}
	}
	return -1
}

// finalizeSession marks the session terminal — AFTER the metrics
// artifact and the end-of-session consolidation pass.
func (r *Runner) finalizeSession(ctx context.Context) {
	if st, _ := r.hub.SessionStatus(); st == types.SessionCompleted {
		return
	}
	r.endMu.Lock()
	reason := r.endReason
	r.endMu.Unlock()
	if reason == "" {
		reason = "session finished"
	}
	_ = r.hub.TransitionSession(ctx, types.SessionCompleted, reason)
}

// allAgentsDone implements the completion rule: every agent is
// STOPPED/FAILED, or terminal-or-WAITING with at least one terminal agent
// (a WAITING agent does not prevent session completion).
func (r *Runner) allAgentsDone() bool {
	states := r.hub.AgentStates()
	if len(states) == 0 {
		return false
	}
	anyTerminal := false
	for _, st := range states {
		switch st {
		case types.AgentStopped, types.AgentFailed:
			anyTerminal = true
		case types.AgentWaiting, types.AgentActive:
			// not done
		}
	}
	if !anyTerminal {
		return false
	}
	for _, st := range states {
		if st == types.AgentActive {
			return false
		}
	}
	return true
}

func (r *Runner) requestEnd(ctx context.Context, reason string) {
	if st, _ := r.hub.SessionStatus(); st == types.SessionCompleted {
		return
	}
	// The terminal transition is deferred to Run (finalizeSession) so the
	// session-end consolidation pass happens after metrics and BEFORE the
	// session is marked terminal.
	r.endMu.Lock()
	if r.endReason == "" {
		r.endReason = reason
	}
	r.endMu.Unlock()
	r.closeEndOnce()
}

// requestEndIfAllStopped checks the completion condition after an
// agent termination and ends the session when every agent is done.
func (r *Runner) requestEndIfAllStopped(ctx context.Context) {
	if r.allAgentsDone() {
		r.requestEnd(ctx, "all agents stopped")
	}
}

func (r *Runner) closeEndOnce() {
	r.endMu.Lock()
	defer r.endMu.Unlock()
	if !r.endClosed {
		r.endClosed = true
		close(r.endCh)
	}
}

func (r *Runner) agentLoop(ctx context.Context, a *Agent) {
	defer r.wg.Done()

	// Recovery: resume unfinished durable work first.
	if err := a.resumePending(ctx); err != nil {
		markFailedBestEffort(ctx, a, err)
		return
	}

	for {
		if ctx.Err() != nil {
			return
		}
		select {
		case <-r.endCh:
			return
		default:
		}
		if a.state.AgentTerminal() {
			// Terminal exit (stop, FAILED, done): re-check the session
			// completion condition — a FAILED exit never passes through the
			// stop path that requests the end.
			r.requestEndIfAllStopped(ctx)
			return
		}

		// Timed sleep is agent-controlled and needs no world tick;
		// relevant events wake suspended agents early. The delayed
		// fallback self-wake shares the same timer, so a real event
		// still cuts it short.
		var timerC <-chan time.Time
		var timer *time.Timer
		wakeAt := a.sleepUntil
		timerForSleep := !wakeAt.IsZero()
		if !a.wakeAfter.IsZero() && (wakeAt.IsZero() || a.wakeAfter.Before(wakeAt)) {
			wakeAt, timerForSleep = a.wakeAfter, false
		}
		if wakeAt.After(time.Now()) {
			timer = time.NewTimer(time.Until(wakeAt))
			timerC = timer.C
		}
		select {
		case sig, ok := <-a.aq.Ch():
			if timer != nil {
				timer.Stop()
			}
			if !ok {
				return // queue closed
			}
			_ = sig
			a.wakeAfter = time.Time{}
			if !a.sleepUntil.IsZero() {
				a.sleepUntil = time.Time{}
				_ = a.hub.SetAgentSleep(ctx, a.id, nil)
			}
		case <-timerC:
			if timer != nil {
				timer.Stop()
			}
			if timerForSleep {
				a.sleepUntil = time.Time{}
				_ = a.hub.SetAgentSleep(ctx, a.id, nil)
			} else {
				a.wakeAfter = time.Time{}
			}
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-r.endCh:
			if timer != nil {
				timer.Stop()
			}
			return
		}

		err := a.cycle(ctx)
		r.noteClosingTurn(a) // goal closing-turn accounting
		if err != nil {
			if errors.Is(err, errAgentDone) {
				r.requestEndIfAllStopped(ctx)
				return
			}
			// Other cycle errors were handled inside the cycle.
		}
	}
}

func (r *Runner) fault(point string) error {
	if r.cfg.FaultHook == nil {
		return nil
	}
	err := r.cfg.FaultHook(point)
	if err != nil {
		r.mu.Lock()
		if r.crash == nil {
			r.crash = err
		}
		r.mu.Unlock()
		r.cancel()
	}
	return err
}

func (r *Runner) hasCrash() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.crash != nil
}

func (r *Runner) crashErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.crash
}

func (r *Runner) writeMetricsArtifact(ctx context.Context) {
	snap := r.hub.Metrics().Snapshot()
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	_ = r.hub.WriteArtifact(ctx, "metrics.json", data)
}

// RequestShutdown triggers a graceful shutdown: agents stop at stage
// boundaries, in-flight cycles stay persisted for recovery, and the session
// remains resumable.
func (r *Runner) RequestShutdown() { r.cancel() }

// MetricsSnapshot returns the session metrics report.
func (r *Runner) MetricsSnapshot() world.MetricsSnapshot {
	return r.hub.Metrics().Snapshot()
}

// LoadPersonas reads every persona folder under dir (folder name =
// agent name). It is a composition-root helper.
func LoadPersonas(dir string) (map[string]*types.Persona, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[string]*types.Persona{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p, err := types.LoadPersona(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("agents: load persona %q: %w", e.Name(), err)
		}
		out[p.Name] = p
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("agents: no personas found under %s", dir)
	}
	return out, nil
}

// goalSummary renders the resolved goal in one line for the startup log.
func goalSummary(g *types.GoalConfig) string {
	return fmt.Sprintf("%s; endorsements %d; hold_events %d; closing_turns %d; visible %v",
		g.ConditionText(), g.Endorsements, g.HoldEvents, g.ClosingTurns, g.Visible)
}

// watchGoal observes the goal-based ending condition:
// when the hub reports the goal reached, the ending sequence runs — the
// optional closing turns, then requestEnd with the goal reason. It also
// covers the resume case: a resumed session whose stored goal already
// holds goes straight to the end (no closing turns are repeated).
func (r *Runner) watchGoal() {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	reached := r.hub.GoalReachedChan()
	for {
		select {
		case <-r.endCh:
			return
		case <-r.runCtx.Done():
			return
		case <-reached:
		case <-ticker.C:
		}
		prog := r.hub.GoalProgress()
		if !prog.Reached {
			continue
		}
		r.goalMu.Lock()
		if r.goalHandled {
			r.goalMu.Unlock()
			return
		}
		r.goalHandled = true
		r.goalMu.Unlock()
		r.handleGoalReached(prog)
		return
	}
}

// handleGoalReached runs the goal ending sequence: closing turns (when
// configured and this run created the session) and then requestEnd with
// the goal reason. Closing turns use normal budget accounting: a cap
// that refuses them skips and counts them; the end still runs.
func (r *Runner) handleGoalReached(prog world.GoalProgress) {
	ctx := context.Background()
	g := r.hub.Config().Goal
	if g == nil {
		return
	}
	// Resume: go straight to the ending sequence (the spec's resume
	// rule); closing turns already committed are never repeated.
	if !r.created || g.ClosingTurns < 1 {
		r.requestEnd(ctx, prog.EndReason)
		return
	}
	states := r.hub.AgentStates()
	var pending []string
	for _, a := range r.agents {
		if st := states[a.id]; st == types.AgentStopped || st == types.AgentFailed {
			continue
		}
		pending = append(pending, a.id)
	}
	if len(pending) == 0 {
		r.requestEnd(ctx, prog.EndReason)
		return
	}
	if bs := r.hub.BudgetStatus(); bs.Exceeded {
		for range pending {
			r.hub.RecordClosingTurnSkipped()
			log.Printf("corridor: session %s closing turn skipped (budget: %s)", r.hub.SessionID(), bs.Reason)
		}
		r.requestEnd(ctx, prog.EndReason)
		return
	}
	r.closingMu.Lock()
	r.closingActive = true
	r.closingPending = map[string]bool{}
	for _, id := range pending {
		r.closingPending[id] = true
	}
	r.closingMu.Unlock()
	log.Printf("corridor: session %s goal reached (%s); %d closing turn(s) scheduled", r.hub.SessionID(), prog.EndReason, len(pending))
	for _, id := range pending {
		r.q.Mark(queue.WakeSignal{AgentID: id, Reason: queue.ReasonEvent})
	}
	// Wait for every closing cycle, bounded: a stuck agent must not
	// block the ending forever.
	bound := 2 * r.cfg.EndPassTimeout
	deadline := time.After(bound)
	for {
		r.closingMu.Lock()
		n := len(r.closingPending)
		r.closingMu.Unlock()
		if n == 0 {
			break
		}
		select {
		case <-r.closingDrain:
		case <-deadline:
			r.closingMu.Lock()
			left := len(r.closingPending)
			r.closingPending = map[string]bool{}
			r.closingMu.Unlock()
			log.Printf("corridor: session %s closing turns: %d agent(s) did not cycle within %s; proceeding to end", r.hub.SessionID(), left, bound)
		case <-r.endCh:
			return // the session ended another way in the meantime
		}
	}
	r.closingMu.Lock()
	r.closingActive = false
	r.closingMu.Unlock()
	r.requestEnd(ctx, prog.EndReason)
}

// noteClosingTurn records the end of one agent's decision cycle while
// the closing phase is active. A cycle the budget refused is counted as
// skipped, not as run.
func (r *Runner) noteClosingTurn(a *Agent) {
	a.runner.closingMu.Lock()
	if !r.closingActive || !r.closingPending[a.id] {
		r.closingMu.Unlock()
		return
	}
	delete(r.closingPending, a.id)
	drained := len(r.closingPending) == 0
	r.closingMu.Unlock()
	if a.closingSkipped {
		// already counted as skipped at refusal
	} else {
		r.hub.RecordClosingTurnRun()
		log.Printf("corridor: session %s closing turn %s done", r.hub.SessionID(), a.id)
	}
	if drained {
		select {
		case r.closingDrain <- struct{}{}:
		default:
		}
	}
}

// closingActive reports whether the closing-turn phase is active.
func (r *Runner) closingTurnsActive() bool {
	r.closingMu.Lock()
	defer r.closingMu.Unlock()
	return r.closingActive
}

// goalStatusSuffix renders the goal status appended to a budget end
// reason: e.g.
// "(goal not reached: 2 of 4 endorsements)". The count is the largest
// endorsement group seen so far.
func (r *Runner) goalStatusSuffix() string {
	prog := r.hub.GoalProgress()
	if !prog.Configured {
		return ""
	}
	if prog.Reached {
		return " (goal reached)"
	}
	return fmt.Sprintf(" (goal not reached: %d of %d endorsements)", prog.Best, prog.Needed)
}

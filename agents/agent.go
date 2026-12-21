package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"corridor/llm"
	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

// errAgentDone ends the agent goroutine (stop, FAILED, or shutdown).
var errAgentDone = errors.New("agents: agent cycle finished")

// Agent is one runner goroutine's state: wake -> read -> decide -> act.
type Agent struct {
	id         string
	persona    *types.Persona
	hub        *world.Hub
	q          queue.Queue
	aq         queue.AgentQueue
	backend    llm.Backend
	cfg        *RunnerConfig
	runner     *Runner
	state      types.AgentState
	sleepUntil time.Time
	// wakeAfter is the in-memory delayed self-wake after a fallback:
	// the agent waits out this deadline unless a real event wakes it
	// at once. Never persisted: recovery simply re-enters the loop.
	wakeAfter           time.Time
	consecutiveFailures int
	// closingSkipped marks the current cycle as a closing turn the
	// budget refused, so the runner counts it as
	// skipped rather than run.
	closingSkipped bool
	// idleWaits counts waits without a sleep in a row with nothing new
	// in between. The first one self-wakes at once; each further one
	// delays the self-wake, doubling from the retry backoff up to the
	// fallback cap, so an agent that keeps choosing to wait does not turn
	// into a loop of model calls. A real event still wakes it at once.
	idleWaits int
}

// resumePending resumes unfinished durable work from the persisted
// lifecycle: it never re-runs an applied action (idempotent
// via action_id) and never silently resumes a FAILED agent.
func (a *Agent) resumePending(ctx context.Context) error {
	cp, err := a.hub.LoadCheckpoint(ctx, a.id)
	if err != nil {
		return err
	}
	if cp.AgentState != "" {
		a.state = cp.AgentState
	}
	if cp.SleepUntil != nil && cp.SleepUntil.After(time.Now()) {
		a.sleepUntil = *cp.SleepUntil
	}
	// FAILED requires inspection and does not silently resume.
	if a.state == types.AgentFailed || a.state == types.AgentStopped {
		return nil
	}
	works, err := a.hub.RecoverPending(ctx)
	if err != nil {
		return err
	}
	var mine *world.PendingWork
	for i := range works {
		if works[i].AgentID == a.id {
			mine = &works[i]
			break
		}
	}
	if mine == nil {
		return nil
	}
	a.hub.RecordRecoveryAttempt()
	if mine.Decision == nil {
		// Interrupted before a decision existed (EVENTS_READ pending): the
		// interrupted LLM request may be repeated on recovery. Fall
		// through to the normal loop, which re-reads events.
		return nil
	}
	d := mine.Decision
	if d.Stage.AtLeast(types.StageActionApplied) || d.Failed != "" {
		// Applied (or terminally rejected) but the cursor was not advanced:
		// advance only; re-application would be a no-op anyway.
		return a.hub.AdvanceCursor(ctx, a.id, d.CursorRanges)
	}
	// DECISION_CREATED / DECISION_PERSISTED: apply idempotently, then
	// advance. The action is applied at most once per action_id.
	_, aerr := a.hub.ApplyDecision(ctx, *d)
	if aerr != nil && !errors.Is(aerr, world.ErrStateConflict) {
		return aerr
	}
	if errors.Is(aerr, world.ErrStateConflict) {
		d.Failed = aerr.Error()
		if perr := a.hub.PersistDecision(ctx, d); perr != nil {
			return perr
		}
	}
	return a.hub.AdvanceCursor(ctx, a.id, d.CursorRanges)
}

// cycle runs one durable lifecycle: EVENTS_READ -> DECISION_CREATED ->
// DECISION_PERSISTED -> ACTION_APPLIED -> CURSOR_ADVANCED. Every
// stage transition is persisted; a crash at any point leaves durable
// evidence for recovery.
func (a *Agent) cycle(ctx context.Context) error {
	h := a.hub

	// --- EVENTS_READ -------------------------------------------------------
	res, err := h.ReadUnread(ctx, a.id)
	if err != nil {
		return a.handleCycleError(ctx, err)
	}
	h.BeginCycle(a.id) // Event-to-wake latency, measured separately
	ranges := cursorRanges(res)
	if err := h.SavePendingRead(ctx, a.id, ranges); err != nil {
		return a.handleCycleError(ctx, err)
	}
	if err := a.runner.fault("after_events_read"); err != nil {
		return errAgentDone
	}

	// --- budget gate is per LLM attempt (enforced, safety cap);
	//     it lives inside the repair loop below so repair attempts count too.

	// --- decide: prompt + bounded repair on invalid output ----------
	// Bounded consolidation: budget-triggered INSIDE the
	// agent's own cycle, before the decision call; at most one call per
	// cycle. Trigger fires only when history retrieval could not fit exceeds the
	// configured threshold.
	stats := &PromptStats{}
	sysBase, user := a.buildPrompt(ctx, res, stats)
	if stats.RetrievalCandidates > 0 {
		h.RecordRetrieval(stats.RetrievalCandidates, stats.RetrievalSelected)
	}
	if stats.OverflowTokens > a.promptBudget(nil).ConsolidateAbove {
		if outcome, cerr := a.consolidateOverflow(ctx, false); cerr != nil {
			return a.handleCycleError(ctx, cerr)
		} else if outcome == ConsolidationDone {
			// Rebuild the prompt so the decision sees the fresh note.
			stats = &PromptStats{}
			sysBase, user = a.buildPrompt(ctx, res, stats)
		}
	}
	var (
		action    types.Action
		valErrors []string
		tokensIn  int
		tokensOut int
		latency   time.Duration
		attempts  int
		valid     bool
	)
	maxAttempts := a.cfg.MaxRepairAttempts + 1
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attempts = attempt
		if err := h.BeginLLMCall(); err != nil {
			var be *world.ErrBudgetExceeded
			if errors.As(err, &be) {
				if a.runner.closingTurnsActive() {
					// A closing turn the cap refuses is skipped and counted;
					// the ending sequence still runs.
					a.closingSkipped = true
					h.RecordClosingTurnSkipped()
					return errAgentDone
				}
				a.runner.requestEnd(ctx, "budget: "+be.Reason+a.runner.goalStatusSuffix())
				return errAgentDone
			}
			return a.handleCycleError(ctx, err)
		}
		sysMsg := sysBase
		if attempt > 1 {
			sysMsg += "\n\nYour previous response was invalid: " +
				strings.Join(valErrors, "; ") +
				"\nRespond with exactly one valid JSON action object and nothing else."
		}
		start := time.Now()
		result, cerr := a.backend.Complete(ctx, sysMsg, user)
		latency = time.Since(start)
		if cerr != nil {
			return a.handleLLMError(ctx, cerr)
		}
		tokensIn += result.Usage.InputTokens
		tokensOut += result.Usage.OutputTokens
		act, perr := parseAction(result.Content)
		if perr != nil {
			h.RecordValidationRetry()
			valErrors = append(valErrors, perr.Error())
			continue
		}
		if rerr := a.resolveSayRoom(act, res); rerr != nil {
			// An unresolvable room choice is rejected with the agent's
			// rooms listed, so the repair loop can ask for an explicit
			// room.
			h.RecordValidationRetry()
			valErrors = append(valErrors, rerr.Error())
			continue
		}
		if verr := h.ValidateAction(a.id, *act); verr != nil {
			h.RecordValidationRetry()
			valErrors = append(valErrors, verr.Error())
			continue
		}
		action = *act
		valid = true
		break
	}
	cost := a.backend.Config().EstimatedCost(llm.Usage{InputTokens: tokensIn, OutputTokens: tokensOut})
	h.RecordLLMUsage(tokensIn, tokensOut, cost, latency)

	if !valid {
		// Bounded repair exhausted -> safe path: wait + error record.
		return a.fallbackWait(ctx, ranges, attempts, valErrors, tokensIn, tokensOut, latency)
	}

	// --- DECISION_CREATED -> DECISION_PERSISTED ----------------------------
	d := types.Decision{
		DecisionID:    types.NewDecisionID(),
		ActionID:      types.NewActionID(),
		SessionID:     h.SessionID(),
		AgentID:       a.id,
		Action:        action,
		TriggerEvents: triggerIDs(res),
		CursorRanges:  ranges,
		Stage:         types.StageDecisionCreated,
		Validation:    &types.ValidationResult{OK: true, Attempts: attempts},
		Model:         a.backend.Config().Model,
		PromptVersion: PromptVersion,
		ConfigVersion: ConfigVersion,
		TokensIn:      tokensIn,
		TokensOut:     tokensOut,
		LatencyMS:     latency.Milliseconds(),
		CreatedAt:     time.Now().UTC(),
		SchemaVersion: types.SchemaVersion,
	}
	if err := h.PersistDecision(ctx, &d); err != nil {
		return a.handleCycleError(ctx, err)
	}
	if err := a.runner.fault("after_decision_persisted"); err != nil {
		return errAgentDone
	}
	d.Stage = types.StageDecisionPersisted
	if err := h.PersistDecision(ctx, &d); err != nil {
		return a.handleCycleError(ctx, err)
	}
	if err := h.SetPendingDecision(ctx, a.id, &d); err != nil {
		return a.handleCycleError(ctx, err)
	}

	// --- ACTION_APPLIED (idempotent via stable action_id) ------------
	if err := a.runner.fault("before_apply"); err != nil {
		return errAgentDone
	}
	if _, aerr := h.ApplyDecision(ctx, d); aerr != nil {
		if errors.Is(aerr, world.ErrStateConflict) {
			// Terminal rejection under the reject policy: record the
			// failure durably and advance the cursor so the batch is not
			// reprocessed forever; the next cycle decides on fresher state.
			d.Failed = aerr.Error()
			if perr := h.PersistDecision(ctx, &d); perr != nil {
				return a.handleCycleError(ctx, perr)
			}
			a.consecutiveFailures++
			if err := h.AdvanceCursor(ctx, a.id, ranges); err != nil {
				return a.handleCycleError(ctx, err)
			}
			return nil
		}
		return a.handleCycleError(ctx, aerr)
	}
	if err := a.runner.fault("after_apply"); err != nil {
		return errAgentDone
	}

	// --- CURSOR_ADVANCED ----------------------------------------------------
	if err := h.AdvanceCursor(ctx, a.id, ranges); err != nil {
		return a.handleCycleError(ctx, err)
	}
	a.consecutiveFailures = 0

	// --- post-action lifecycle ---------------------------
	if action.Action != types.ActionWait || action.SleepMS > 0 || hasNewEvents(a.id, res) {
		a.idleWaits = 0
	}
	switch action.Action {
	case types.ActionWait:
		if action.SleepMS > 0 {
			// Agent-controlled timed sleep; no world tick.
			a.sleepUntil = time.Now().Add(time.Duration(action.SleepMS) * time.Millisecond)
			if err := h.SetAgentSleep(ctx, a.id, &a.sleepUntil); err != nil {
				return a.handleCycleError(ctx, err)
			}
			a.state = types.AgentWaiting
		} else if a.idleWaits > 0 {
			// Another wait with nothing new since the last one: cycle
			// again only after a growing delay, unless an event comes first.
			a.wakeAfter = time.Now().Add(a.idleBackoff())
			a.idleWaits++
		} else {
			// Consecutive decision cycle without external events:
			// self-wake once. Autonomy does not mean a busy loop.
			a.idleWaits = 1
			a.q.Mark(queue.WakeSignal{AgentID: a.id, Reason: queue.ReasonSelf})
		}
	case types.ActionStop:
		if err := h.TransitionAgent(ctx, a.id, types.AgentStopped, "agent decided to stop"); err != nil {
			return a.handleCycleError(ctx, err)
		}
		a.state = types.AgentStopped
		a.runner.requestEndIfAllStopped(ctx)
		return errAgentDone
	}
	return nil
}

// fallbackWait implements the safe failure path: on validation
// repair exhaustion the action falls back to wait and an error record is
// durably kept; the agent transitions (FAILED only after bounded
// consecutive failures).
func (a *Agent) fallbackWait(ctx context.Context, ranges []types.CursorRange, attempts int, valErrors []string, tokensIn, tokensOut int, latency time.Duration) error {
	h := a.hub
	d := types.Decision{
		DecisionID:    types.NewDecisionID(),
		ActionID:      types.NewActionID(),
		SessionID:     h.SessionID(),
		AgentID:       a.id,
		Action:        types.Action{SchemaVersion: types.SchemaVersion, Action: types.ActionWait},
		CursorRanges:  ranges,
		Stage:         types.StageDecisionCreated,
		Validation:    &types.ValidationResult{OK: false, Attempts: attempts, Errors: valErrors, Fallback: true},
		Model:         a.backend.Config().Model,
		PromptVersion: PromptVersion,
		ConfigVersion: ConfigVersion,
		TokensIn:      tokensIn,
		TokensOut:     tokensOut,
		LatencyMS:     latency.Milliseconds(),
		CreatedAt:     time.Now().UTC(),
		SchemaVersion: types.SchemaVersion,
	}
	if err := h.PersistDecision(ctx, &d); err != nil {
		return a.handleCycleError(ctx, err)
	}
	d.Stage = types.StageDecisionPersisted
	if err := h.PersistDecision(ctx, &d); err != nil {
		return a.handleCycleError(ctx, err)
	}
	if _, err := h.ApplyDecision(ctx, d); err != nil {
		return a.handleCycleError(ctx, err)
	}
	if err := h.AdvanceCursor(ctx, a.id, ranges); err != nil {
		return a.handleCycleError(ctx, err)
	}
	a.consecutiveFailures++
	if a.consecutiveFailures >= a.cfg.MaxConsecutiveFailures {
		a.markFailed(ctx, fmt.Errorf("validation repair exhausted %d times consecutively", a.consecutiveFailures))
		return nil
	}
	// Liveness with a soft cost: the fallback IS a wait, and a wait must
	// leave a wake path — but waking at once with nothing new to read
	// tends to repeat the same failure, spend the repair attempts again
	// and reach the failure bound within seconds. The self-wake is
	// therefore delayed by a backoff that doubles per consecutive
	// fallback, starting at the configured retry backoff and capped;
	// any real event still wakes the agent at once. The session still
	// cannot hang: when every agent is in fallback, each wakes after
	// its delay and either recovers or reaches the failure bound.
	delay := a.cfg.RetryBackoff
	for i := 1; i < a.consecutiveFailures && delay < a.cfg.FallbackBackoffCap; i++ {
		delay *= 2
	}
	if delay > a.cfg.FallbackBackoffCap {
		delay = a.cfg.FallbackBackoffCap
	}
	a.wakeAfter = time.Now().Add(delay)
	return nil
}

// handleLLMError applies bounded retry semantics: the backend
// already performed its bounded retries; if the agent keeps failing it
// transitions to FAILED (terminal) instead of looping forever, while
// the rest of the session continues (recoverable execution).
func (a *Agent) handleLLMError(ctx context.Context, err error) error {
	a.consecutiveFailures++
	a.hub.RecordProcessError()
	if a.consecutiveFailures >= a.cfg.MaxConsecutiveFailures {
		a.markFailed(ctx, err)
		return errAgentDone
	}
	// Schedule another cycle after a bounded backoff (no world tick).
	select {
	case <-ctx.Done():
		return errAgentDone
	case <-time.After(a.cfg.RetryBackoff):
	}
	a.q.Mark(queue.WakeSignal{AgentID: a.id, Reason: queue.ReasonSelf})
	return nil
}

func (a *Agent) handleCycleError(ctx context.Context, err error) error {
	a.hub.RecordProcessError()
	a.consecutiveFailures++
	if a.consecutiveFailures >= a.cfg.MaxConsecutiveFailures {
		a.markFailed(ctx, err)
		return errAgentDone
	}
	select {
	case <-ctx.Done():
		return errAgentDone
	case <-time.After(a.cfg.RetryBackoff):
	}
	a.q.Mark(queue.WakeSignal{AgentID: a.id, Reason: queue.ReasonSelf})
	return nil
}

func (a *Agent) markFailed(ctx context.Context, cause error) {
	_ = a.hub.TransitionAgent(ctx, a.id, types.AgentFailed, cause.Error())
	a.state = types.AgentFailed
}

func markFailedBestEffort(ctx context.Context, a *Agent, cause error) {
	_ = a.hub.TransitionAgent(ctx, a.id, types.AgentFailed, "recovery failed: "+cause.Error())
	a.state = types.AgentFailed
}

// parseAction extracts one JSON action object from LLM output, tolerating
// code fences and surrounding prose. Anything else is invalid.
func parseAction(content string) (*types.Action, error) {
	s := strings.TrimSpace(content)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "{"); i >= 0 {
		if j := strings.LastIndex(s, "}"); j > i {
			s = s[i : j+1]
		}
	}
	var a types.Action
	if err := json.Unmarshal([]byte(s), &a); err != nil {
		return nil, fmt.Errorf("response is not a JSON action object (%v)", err)
	}
	return &a, nil
}

// resolveSayRoom fills the room of a room-less say: the room whose
// event triggered the cycle when that is unambiguous, otherwise the
// agent's only room. An ambiguous choice (several rooms, no triggering
// room event) is reported so the cycle rejects the action with the
// agent's rooms listed. Sessions without a rooms declaration keep the
// shared lobby and need no argument.
func (a *Agent) resolveSayRoom(act *types.Action, res *world.ReadResult) error {
	if act.Action != types.ActionSay || act.Room != "" {
		return nil
	}
	var trig []types.Event
	for _, evs := range res.Batches {
		trig = append(trig, evs...)
	}
	choice := a.hub.ResolveSayRoom(a.id, trig)
	if choice.Room != "" {
		act.Room = choice.Room
		return nil
	}
	if choice.Ambiguous {
		return fmt.Errorf("say needs a room: you are in rooms %s; set \"room\" to one of them", strings.Join(choice.Rooms, ", "))
	}
	return nil
}

// cursorRanges derives the per-stream processed ranges from a read result.
func cursorRanges(res *world.ReadResult) []types.CursorRange {
	out := make([]types.CursorRange, 0, len(res.Cursors))
	for stream, from := range res.Cursors {
		to := from
		for _, ev := range res.Batches[stream] {
			if ev.StreamSeq > to {
				to = ev.StreamSeq
			}
		}
		out = append(out, types.CursorRange{Stream: stream, From: from, To: to})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Stream < out[j].Stream })
	return out
}

// triggerIDs lists the event IDs processed this cycle, in deterministic
// (stream, seq) order (decisions carry triggering event IDs).
func triggerIDs(res *world.ReadResult) []string {
	var ids []string
	streams := make([]string, 0, len(res.Batches))
	for s := range res.Batches {
		streams = append(streams, string(s))
	}
	sort.Strings(streams)
	for _, ss := range streams {
		for _, ev := range res.Batches[types.StreamID(ss)] {
			ids = append(ids, ev.EventID)
		}
	}
	return ids
}

// idleBackoff is the delay before the next self-wake after idleWaits
// waits without a sleep: the retry backoff, doubled per further wait,
// capped at the fallback cap.
func (a *Agent) idleBackoff() time.Duration {
	delay := a.cfg.RetryBackoff
	for i := 1; i < a.idleWaits && delay < a.cfg.FallbackBackoffCap; i++ {
		delay *= 2
	}
	if delay > a.cfg.FallbackBackoffCap {
		delay = a.cfg.FallbackBackoffCap
	}
	return delay
}

// hasNewEvents reports whether a read returned anything besides the
// agent's own writes.
func hasNewEvents(agentID string, res *world.ReadResult) bool {
	for _, batch := range res.Batches {
		for _, ev := range batch {
			if !isEcho(agentID, ev) {
				return true
			}
		}
	}
	return false
}

// Package agents hosts the runner goroutines: wake -> read -> decide ->
// act (R2.2). Agents depend on world, llm, queue and types; they NEVER
// touch storage directly (R2.7) — all durable reads/writes go through the
// world module's explicit interfaces.
//
// There is no world tick and no central scheduler (R1.1): agents run
// autonomous loops driven by in-process wake-up signals, durable-event
// reads after persisted cursors, agent-controlled sleeps and startup
// reconciliation (R2.4, R3.12).
package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"corridor/llm"
	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

// PromptVersion and ConfigVersion identify the prompt/config generation
// for decision records and recovery (R4.3, R5.3).
const (
	PromptVersion = "corridor-prompt-v1"
	ConfigVersion = "corridor-config-v1"
)

// RunnerConfig configures a Runner (the session host).
type RunnerConfig struct {
	DataDir        string
	SessionID      string // empty -> create a new session
	Topic          string
	Personas       map[string]*types.Persona // loaded by the composition root (R2.2)
	Backends       map[string]llm.Backend    // injected backends (tests/dry runs); nil -> OpenAI-compatible
	LLM            llm.Config
	ConflictPolicy string        // "lww" (default) | "reject" (R3.11)
	PrivateChannel bool          // enable the note action (M3 private channel)
	Budgets        types.Budgets // session execution budgets (R5.6, enforced)
	Subscriptions  map[string][]string
	ModelSettings  map[string]types.ModelSettings

	MaxRepairAttempts      int // bounded repair on invalid output (R4.4); default 3
	MaxConsecutiveFailures int // -> agent FAILED (R2.9); default 3
	ContextWindow          int // public transcript digest size in prompts; default 80
	RetryBackoff           time.Duration
	SkipLLMCheck           bool // skip the R6.4 endpoint reachability diagnostic

	// FaultHook is a test seam for crash-recovery tests (R3.6, T5/T6):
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
	if c.RetryBackoff <= 0 {
		c.RetryBackoff = 250 * time.Millisecond
	}
	if c.DataDir == "" {
		c.DataDir = "corridor-data"
	}
}

// Runner hosts one session: the hub, the wake-up queues and all agent
// goroutines (R2.1: one binary, one process).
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
	mu        sync.Mutex
	wg        sync.WaitGroup
	crash     error
}

// NewRunner loads personas, bootstraps (or resumes) the session, wires
// modules and runs startup diagnostics (R6.4: fail fast with a clear error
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
		Budgets:        cfg.Budgets,
		Subscriptions:  cfg.Subscriptions,
		ModelSettings:  cfg.ModelSettings,
		PromptVersion:  PromptVersion,
	}
	// On resume, the durable session config is authoritative; these options
	// only apply to a newly created session.
	hub, created, err := world.BootstrapSession(ctx, opts, q)
	if err != nil {
		return nil, err
	}

	// Startup diagnostics (R6.4).
	if cfg.Backends == nil && !cfg.SkipLLMCheck {
		if err := llm.Reachable(cfg.LLM, 5*time.Second); err != nil {
			return nil, fmt.Errorf("agents: startup diagnostic failed: %w", err)
		}
	}

	runCtx, cancel := context.WithCancel(context.Background())
	r := &Runner{
		cfg:     cfg,
		hub:     hub,
		q:       q,
		created: created,
		runCtx:  runCtx,
		cancel:  cancel,
		endCh:   make(chan struct{}),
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
// a crash is simulated, or ctx is cancelled (graceful shutdown, R6.1:
// in-flight cycles are persisted for recovery, never silently lost).
func (r *Runner) Run(ctx context.Context) error {
	// Kickoff: a new session wakes every agent once so they may initiate
	// autonomously without any world tick (R2.4, T9). A resumed session
	// relies on reconciliation (R3.12) and persisted lifecycle state.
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

	// Monitor: session completion conditions (R6.2) and crash detection.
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
		// Graceful shutdown (R6.1): stop scheduling new work; agents finish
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
	r.writeMetricsArtifact(context.Background())

	if err := r.crashErr(); err != nil {
		return fmt.Errorf("agents: simulated crash: %w", err)
	}
	if ctx.Err() != nil {
		return nil
	}
	return nil
}

// allAgentsDone implements the R6.2/R2.9 completion rule: every agent is
// STOPPED/FAILED, or terminal-or-WAITING with at least one terminal agent
// (a WAITING agent does not prevent session completion, R2.9).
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
	if err := r.hub.TransitionSession(ctx, types.SessionCompleted, reason); err != nil {
		// Another path may have completed it concurrently; that is fine.
		if st2, _ := r.hub.SessionStatus(); st2 != types.SessionCompleted {
			return
		}
	}
	r.closeEndOnce()
}

// requestEndIfAllStopped checks the R6.2 completion condition after an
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

	// Recovery (R3.6, R6.1): resume unfinished durable work first.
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
			return
		}

		// Timed sleep is agent-controlled and needs no world tick (R2.4);
		// relevant events wake suspended agents early.
		var timerC <-chan time.Time
		var timer *time.Timer
		if a.sleepUntil.After(time.Now()) {
			timer = time.NewTimer(time.Until(a.sleepUntil))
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
			if !a.sleepUntil.IsZero() {
				a.sleepUntil = time.Time{}
				_ = a.hub.SetAgentSleep(ctx, a.id, nil)
			}
		case <-timerC:
			if timer != nil {
				timer.Stop()
			}
			a.sleepUntil = time.Time{}
			_ = a.hub.SetAgentSleep(ctx, a.id, nil)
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

		if err := a.cycle(ctx); err != nil {
			if errors.Is(err, errAgentDone) {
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

// RequestShutdown triggers a graceful shutdown (R6.1): agents stop at stage
// boundaries, in-flight cycles stay persisted for recovery, and the session
// remains resumable.
func (r *Runner) RequestShutdown() { r.cancel() }

// MetricsSnapshot returns the session metrics report (R5.6).
func (r *Runner) MetricsSnapshot() world.MetricsSnapshot {
	return r.hub.Metrics().Snapshot()
}

// LoadPersonas reads every persona folder under dir (R2.5: folder name =
// agent name). It is a composition-root helper (R2.2).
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

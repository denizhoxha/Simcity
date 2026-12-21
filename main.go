// Corridor — an event-driven, modular-monolith multi-agent world
// (requirements_corridor_v0.3.1-fs.md). One binary, one process: the
// runner hosts the event streams, the queues and all agents. The
// only runtime requirement is an LLM endpoint; ZERO external
// infrastructure.
//
// main.go is the composition root only: it loads personas and wires
// modules. Secrets come from environment variables named in flags/config —
// never embedded here, in objects, logs or exports.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"corridor/agents"
	"corridor/llm"
	"corridor/types"
)

func main() {
	var (
		dataDir        = flag.String("data-dir", "corridor-data", "local data directory")
		topic          = flag.String("topic", "Austria, hour 40 of a 72-hour winter blackout. The crisis cabinet must decide: restore power province-by-province or all-at-once; who receives the last generators and hospital fuel; whether the Bundesheer is deployed to the streets; and what the nation is told tonight. IMPORTANT: this is a political room - you have two private actions: note (a written memo, a matter of record) and whisper (spoken in confidence, settled in the corridor). Use them to coach allies, trade favours, warn each other, and settle arrangements before they go public.", "session topic")
		personasDir    = flag.String("personas", "personas-at-crisis", "persona folders")
		agentFilter    = flag.String("agents", "", "comma-separated subset of persona names to run (default: all)")
		sessionID      = flag.String("session-id", "", "resume an existing session instead of creating one")
		llmURL         = flag.String("llm-url", "http://127.0.0.1:8000/v1/chat/completions", "OpenAI-compatible chat completions endpoint")
		llmModel       = flag.String("llm-model", "Duckets/Qwen4-35B-A3B-Splash-8bit", "model name")
		llmKeyEnv      = flag.String("llm-key-env", "", "name of the env var holding the LLM API key; empty = no auth")
		temperature    = flag.Float64("temperature", 0.7, "sampling temperature")
		maxLLMCalls    = flag.Int("max-llm-calls", 0, "session budget: max LLM calls (0 = unlimited)")
		maxTokens      = flag.Int("max-tokens", 0, "session budget: max tokens (0 = unlimited)")
		maxCost        = flag.Float64("max-cost", 0, "session budget: max estimated USD cost (0 = unlimited)")
		maxWallClock   = flag.Float64("max-wall-clock", 0, "session budget: max wall-clock seconds (0 = unlimited)")
		conflictPolicy = flag.String("conflict-policy", "lww", "world-state conflict policy: lww | reject")
		privateCh      = flag.Bool("private", true, "enable the private note channel")
		carryoverCh    = flag.Bool("carryover", true, "cross-session carryover memory for new sessions (-carryover=false to disable)")
		skipLLMCheck   = flag.Bool("skip-llm-check", false, "skip the LLM endpoint reachability diagnostic")
		maxRepair      = flag.Int("max-repair", 3, "bounded repair attempts on invalid LLM output")
		probeSession   = flag.String("probe", "", "offline recall probe: run against an existing session id and exit")
		probeAgent     = flag.String("probe-agent", "", "probe: agent to measure (required with -probe)")
		probePosition  = flag.Int64("probe-position", 0, "probe: public stream position; 0 = end of session")
		probeLegacy    = flag.Bool("probe-legacy", false, "probe: score the prompt builder baseline")
		probeTotal     = flag.Int("probe-total-tokens", 0, "probe: override the prompt budget total (0 = session config); observer experiment for retrieval selection")
		probeLLM       = flag.Bool("probe-llm", false, "probe: also score with the LLM endpoint (-llm-url)")
		consAbove      = flag.Int("consolidate-above", 0, "new sessions only: override the in-cycle consolidation trigger (tokens; 0 = default 1500); observer experiment for supersession")
		roomsFile      = flag.String("rooms-file", "", "rooms file for NEW sessions: static room declaration JSON (with -session-id the stored rooms win)")
		goalFlag       = flag.String("goal", "", "optional session goal, simple form 'key=value' (string value): the session ends when the goal holds")
		goalFile       = flag.String("goal-file", "", "optional session goal from a JSON file (full object; -goal and -goal-file are mutually exclusive)")
		goalEndorse    = flag.String("goal-endorsements", "", "goal endorsements: N | all | majority (default: majority when a goal is set)")
		humanName      = flag.String("human", "", "NEW sessions: seat one human participant with this name; they act through <session>/inbox/<name>/")
		humanRole      = flag.String("human-role", "", "human seat: optional role shown to agents (disclosed sessions only)")
		humanRooms     = flag.String("human-rooms", "", "human seat: comma-separated rooms to sit in (requires -rooms-file; default: the rooms the rooms file lists the human in)")
		humanCamo      = flag.Bool("human-camouflaged", false, "human seat: list the human like an agent, without telling agents a person is present")
		humanWait      = flag.Int("human-wait", types.DefaultHumanWaitSeconds, "human seat: seconds a room waits after an agent names the human")
	)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	personas, err := agents.LoadPersonas(*personasDir)
	if err != nil {
		log.Fatalf("corridor: load personas: %v", err)
	}
	if *agentFilter != "" {
		filtered := map[string]*types.Persona{}
		for _, name := range strings.Split(*agentFilter, ",") {
			name = strings.TrimSpace(name)
			if p, ok := personas[name]; ok {
				filtered[name] = p
			} else {
				log.Fatalf("corridor: unknown persona %q (available: %s)", name, sortedKeys(personas))
			}
		}
		personas = filtered
	}

	// Offline recall probe: observer-side, not part
	// of a session; exits after writing the artifact.
	if *probeSession != "" {
		if *probeAgent == "" {
			log.Fatalf("corridor: -probe requires -probe-agent")
		}
		opts := agents.ProbeOptions{
			DataDir:     *dataDir,
			SessionID:   *probeSession,
			Personas:    personas,
			Agent:       *probeAgent,
			PositionSeq: *probePosition,
			Legacy:      *probeLegacy,
		}
		if *probeTotal > 0 {
			// Patch ONLY the total: the session's own shares and weights
			// stay in force.
			opts.TotalTokensOverride = *probeTotal
		}
		if *probeLLM {
			opts.LLM = llm.NewOpenAI(llm.Config{
				BaseURL:     *llmURL,
				Model:       *llmModel,
				APIKeyEnv:   *llmKeyEnv,
				Temperature: 0,
				Timeout:     120 * time.Second,
				MaxRetries:  2,
			})
		}
		rep, err := agents.RunProbe(ctx, opts)
		if err != nil {
			log.Fatalf("corridor: probe: %v", err)
		}
		data, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println(string(data))
		return
	}

	cfg := agents.RunnerConfig{
		DataDir:        *dataDir,
		SessionID:      *sessionID,
		Topic:          *topic,
		Personas:       personas,
		ConflictPolicy: *conflictPolicy,
		PrivateChannel: *privateCh,
		Carryover:      *carryoverCh,
		Budgets: types.Budgets{
			MaxLLMCalls:     *maxLLMCalls,
			MaxTokens:       *maxTokens,
			MaxCostUSD:      *maxCost,
			MaxWallClockSec: *maxWallClock,
		},
		SkipLLMCheck:      *skipLLMCheck,
		MaxRepairAttempts: *maxRepair,
		LLM: llm.Config{
			BaseURL:     *llmURL,
			Model:       *llmModel,
			APIKeyEnv:   *llmKeyEnv,
			Temperature: *temperature,
			Timeout:     120 * time.Second,
			MaxRetries:  2,
		},
	}
	if *consAbove > 0 {
		// Observer experiment (supersession): the trigger threshold is
		// part of the prompt budget config recorded for a NEW session; on
		// resume the durable session config stays authoritative.
		pb := agents.DefaultPromptBudget()
		pb.ConsolidateAbove = *consAbove
		cfg.PromptBudget = pb
	}

	// Human seat: NEW sessions only; on resume the stored seat wins.
	var participantNames = personaNames(personas)
	if *humanName != "" && *sessionID == "" {
		seat := types.HumanSeat{Name: *humanName, Role: *humanRole, WaitSeconds: *humanWait}
		if *humanCamo {
			seat.Disclosure = types.DisclosureCamouflaged
		}
		seat.Normalize()
		if err := types.ValidateHumans([]types.HumanSeat{seat}, participantNames); err != nil {
			log.Fatalf("corridor: %v", err)
		}
		cfg.Humans = []types.HumanSeat{seat}
		participantNames = append(participantNames, seat.Name)
	} else if *humanRooms != "" && *humanName == "" {
		log.Fatalf("corridor: -human-rooms requires -human")
	}

	// Static rooms: parsed and checked here for NEW sessions; on
	// resume the stored declaration is authoritative (the runner logs
	// this).
	if *roomsFile == "" && *humanRooms != "" && *sessionID == "" {
		log.Fatalf("corridor: -human-rooms requires -rooms-file (without one the human sits in the shared room)")
	}
	if *roomsFile != "" {
		data, rerr := os.ReadFile(*roomsFile)
		if rerr != nil {
			log.Fatalf("corridor: read -rooms-file: %v", rerr)
		}
		rooms, perr := types.ParseRoomsConfig(data)
		if perr != nil {
			log.Fatalf("corridor: %v", perr)
		}
		rooms.Normalize() // omitted caps take the documented defaults
		if len(cfg.Humans) == 1 && *humanRooms != "" {
			if err := rooms.AddMember(cfg.Humans[0].Name, strings.Split(*humanRooms, ",")); err != nil {
				log.Fatalf("corridor: -human-rooms: %v", err)
			}
		}
		if *sessionID != "" {
			log.Printf("corridor: resuming session %s; the stored rooms are authoritative — the rooms file is ignored", *sessionID)
		} else if verr := types.ValidateRoomsConfig(rooms, participantNames); verr != nil {
			log.Fatalf("corridor: %v", verr)
		}
		cfg.Rooms = rooms
	}

	// Goal-based ending: flags for NEW sessions only; on
	// resume the stored goal is authoritative (the runner logs this).
	if *goalFlag != "" && *goalFile != "" {
		log.Fatalf("corridor: use -goal or -goal-file, not both")
	}
	if *goalFlag != "" || *goalFile != "" {
		var input types.GoalInput
		if *goalFlag != "" {
			key, value, ok := strings.Cut(*goalFlag, "=")
			if !ok || key == "" || value == "" {
				log.Fatalf("corridor: -goal wants 'key=value' (simple form, string value)")
			}
			input = types.SimpleGoal(key, value)
		} else {
			data, rerr := os.ReadFile(*goalFile)
			if rerr != nil {
				log.Fatalf("corridor: read -goal-file: %v", rerr)
			}
			input, err = types.ParseGoalInput(data)
			if err != nil {
				log.Fatalf("corridor: %v", err)
			}
		}
		if *goalEndorse != "" {
			input.EndorsementsSpec = *goalEndorse
			input.EndorsementsNum = 0
		}
		cfg.Goal = &input
	}
	if *goalEndorse != "" && cfg.Goal == nil && *sessionID == "" {
		log.Fatalf("corridor: -goal-endorsements requires -goal or -goal-file")
	}

	runner, err := agents.NewRunner(ctx, cfg)
	if err != nil {
		log.Fatalf("corridor: %v", err)
	}

	log.Printf("corridor: session %s (data dir %s, %d agents, private channel %v, conflict policy %s)",
		runner.SessionID(), *dataDir, len(personas), *privateCh, *conflictPolicy)

	if err := runner.Run(ctx); err != nil {
		log.Printf("corridor: run ended: %v", err)
	}

	// Session report: percentiles as well as averages.
	snap := runner.MetricsSnapshot()
	st, reason := runner.Hub().SessionStatus()
	log.Printf("corridor: session %s state=%s reason=%q", runner.SessionID(), st, reason)
	report, _ := json.MarshalIndent(snap, "", "  ")
	fmt.Println(string(report))
}

// personaNames lists the persona names in sorted order.
func personaNames(m map[string]*types.Persona) []string {
	out := make([]string, 0, len(m))
	for n := range m {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func sortedKeys(m map[string]*types.Persona) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// simple insertion sort; persona counts are tiny
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return strings.Join(keys, ", ")
}

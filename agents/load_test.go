package agents_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"corridor/agents"
	"corridor/llm"
	"corridor/types"
)

// Load harness for one-room sessions: N agents, each saying a fixed
// number of short messages, against scripted backends (no model). It
// measures what a session of that size costs today: wall time, event
// throughput, wake fan-out, backend calls, memory, files on disk and
// restart/resume time. It is skipped in the normal test run; enable it
// with CORRIDOR_LOAD=<agent count> (messages per agent default 10,
// override with CORRIDOR_LOAD_MESSAGES). With CORRIDOR_LOAD_ROOMS=<size>
// the agents are split into static rooms of that size, bridged between
// neighbouring rooms, and every say names its room.
//
//	corridor> CORRIDOR_LOAD=50 go test ./agents -run TestSessionLoad -v -timeout 0
//	corridor> CORRIDOR_LOAD=200 CORRIDOR_LOAD_ROOMS=10 go test ./agents -run TestSessionLoad -v -timeout 0
//
// The session workload is deterministic: every agent says exactly
// CORRIDOR_LOAD_MESSAGES short messages (each message wakes every
// agent), then goes into a long voluntary sleep, so no further events
// are produced. The harness polls for the message target, requests a
// graceful shutdown (the session stays resumable), then measures the
// restart cost of the same session in a second runner.

const (
	loadEnv        = "CORRIDOR_LOAD"
	loadMsgEnv     = "CORRIDOR_LOAD_MESSAGES"
	loadRoomsEnv   = "CORRIDOR_LOAD_ROOMS"
	loadTimeoutCap = 10 * time.Minute
)

// loadBackend is the scripted, model-free backend of the harness: the
// first `messages` calls answer with a short say, every later call with
// a long voluntary sleep, so the workload is exactly N*messages public
// messages and then a quiet session. Event wakes cut the sleep short,
// but each early wake only draws another sleep — the backend never runs
// out of answers. With a room set, the says name that room.
type loadBackend struct {
	mu       sync.Mutex
	name     string
	room     string
	messages int
	calls    int
}

func (b *loadBackend) Complete(_ context.Context, system, user string) (*llm.Result, error) {
	b.mu.Lock()
	b.calls++
	n := b.calls
	b.mu.Unlock()
	var content string
	if n <= b.messages {
		text := fmt.Sprintf("Load message %d of %d from %s. The grid holds.", n, b.messages, b.name)
		if b.room != "" {
			content = fmt.Sprintf(`{"schema_version":2,"action":"say","room":"%s","text":%q}`, b.room, text)
		} else {
			content = sayAction(text)
		}
	} else {
		content = waitAction(3600000)
	}
	return &llm.Result{
		Content: content,
		Usage:   llm.Usage{InputTokens: (len(system) + len(user)) / 4, OutputTokens: len(content) / 4},
		Latency: time.Millisecond,
		Model:   "load",
	}, nil
}

func (b *loadBackend) Capabilities() llm.Capabilities {
	return llm.Capabilities{UsageReporting: true}
}

func (b *loadBackend) Config() llm.Config { return llm.Config{Model: "load"} }

func (b *loadBackend) CallCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func countFiles(t *testing.T, root string) int {
	t.Helper()
	n := 0
	err := filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSessionLoad(t *testing.T) {
	nStr := os.Getenv(loadEnv)
	if nStr == "" {
		t.Skip("set CORRIDOR_LOAD=<agents> to run the session load harness")
	}
	n, err := strconv.Atoi(nStr)
	if err != nil || n < 2 {
		t.Fatalf("%s must be an agent count >= 2, got %q", loadEnv, nStr)
	}
	messages := 10
	if s := os.Getenv(loadMsgEnv); s != "" {
		if messages, err = strconv.Atoi(s); err != nil || messages < 1 {
			t.Fatalf("%s must be a message count >= 1, got %q", loadMsgEnv, s)
		}
	}

	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("Load%04d", i)
	}

	// With CORRIDOR_LOAD_ROOMS=<size> the agents are split into static
	// rooms of that size; the first member of every room except the last
	// also sits in the next room — the bridge between neighbouring rooms.
	// Every agent's says name its first room, so each message lands on
	// exactly one room's stream.
	roomsSize := 0
	if s := os.Getenv(loadRoomsEnv); s != "" {
		var err error
		if roomsSize, err = strconv.Atoi(s); err != nil || roomsSize < 2 {
			t.Fatalf("%s must be a room size >= 2, got %q", loadRoomsEnv, s)
		}
	}
	var roomsCfg *types.RoomsConfig
	firstRoom := map[string]string{}
	if roomsSize > 0 {
		var defs []types.RoomDef
		for start := 0; start < n; start += roomsSize {
			id := fmt.Sprintf("r%03d", start/roomsSize)
			end := min(start+roomsSize, n)
			members := append([]string{}, names[start:end]...)
			defs = append(defs, types.RoomDef{ID: id, Members: members})
			for _, m := range members {
				if _, seen := firstRoom[m]; !seen {
					firstRoom[m] = id
				}
			}
		}
		// Bridges: each room's first member (except the last room's) also
		// joins the next room, linking neighbouring rooms.
		for i := 0; i+1 < len(defs); i++ {
			defs[i+1].Members = append(defs[i+1].Members, defs[i].Members[0])
		}
		roomsCfg = &types.RoomsConfig{
			MaxMembersPerRoom: roomsSize + 1, // a bridge counts towards the room it joins
			MaxRoomsPerAgent:  2,
			Rooms:             defs,
		}
	}
	backends := map[string]llm.Backend{}
	for _, name := range names {
		backends[name] = &loadBackend{name: name, room: firstRoom[name], messages: messages}
	}
	// In-cycle consolidation is off for the harness: its extra backend
	// calls would consume the scripted answers and blur the workload.
	pb := agents.DefaultPromptBudget()
	pb.ConsolidateAbove = 1 << 30
	dir := t.TempDir()
	r := newRunner(t, dir, testRunnerOpts{
		agents:       names,
		backends:     backends,
		private:      true,
		retryBackoff: time.Millisecond,
		promptBudget: &pb,
		rooms:        roomsCfg,
	})
	target := n * messages
	if roomsCfg != nil {
		t.Logf("load harness: %d agents x %d messages in %d rooms of %d (bridged), target %d public messages",
			n, messages, len(roomsCfg.Rooms), roomsSize, target)
	} else {
		t.Logf("load harness: %d agents x %d messages (target %d public messages)", n, messages, target)
	}

	start := time.Now()
	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(context.Background()) }()

	// Poll for the message target; log progress every 10s. A session
	// that does not reach the target within the cap is stopped and
	// recorded as incomplete.
	var ms runtime.MemStats
	completed := false
	tick := time.NewTicker(250 * time.Millisecond)
	progress := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	defer progress.Stop()
	deadline := time.After(loadTimeoutCap)
poll:
	for {
		snap := r.MetricsSnapshot()
		says := snap.ActionsByType["say"]
		if says >= target {
			completed = true
			break poll
		}
		select {
		case <-runDone:
			completed = says >= target
			break poll
		case <-progress.C:
			t.Logf("progress: %s elapsed, says=%d/%d commits=%d wakes=%d llm_calls=%d",
				time.Since(start).Round(time.Second), says, target, snap.Commits, snap.WakeSignalsSent, snap.LLMCalls)
		case <-deadline:
			t.Logf("TIMEOUT after %s: says=%d commits=%d wakes=%d — session did not finish in the cap",
				time.Since(start).Round(time.Millisecond), says, snap.Commits, snap.WakeSignalsSent)
			states := r.Hub().AgentStates()
			var active, waiting int
			for _, st := range states {
				switch st {
				case types.AgentActive:
					active++
				case types.AgentWaiting:
					waiting++
				}
			}
			t.Logf("TIMEOUT state: %d active, %d waiting, %d other", active, waiting, len(states)-active-waiting)
			break poll
		case <-tick.C:
		}
	}
	runtime.ReadMemStats(&ms)
	r.RequestShutdown()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("graceful shutdown did not finish within 30s")
	}
	elapsed := time.Since(start)

	snap := r.MetricsSnapshot()
	says := snap.ActionsByType["say"]
	files := countFiles(t, dir)

	t.Logf("RESULT agents=%d messages_per_agent=%d completed=%v", n, messages, completed)
	t.Logf("RESULT wall_time=%s", elapsed.Round(time.Millisecond))
	t.Logf("RESULT events_committed=%d events_per_second=%.1f", snap.Commits,
		float64(snap.Commits)/elapsed.Seconds())
	t.Logf("RESULT public_messages=%d wake_signals_sent=%d wakes_per_public_message=%.1f",
		says, snap.WakeSignalsSent, float64(snap.WakeSignalsSent)/float64(max(says, 1)))
	t.Logf("RESULT backend_calls=%d calls_per_public_message=%.2f", snap.LLMCalls,
		float64(snap.LLMCalls)/float64(max(says, 1)))
	t.Logf("RESULT memory heap_sys_mb=%.1f heap_inuse_mb=%.1f total_alloc_mb=%.1f sys_mb=%.1f",
		float64(ms.HeapSys)/1e6, float64(ms.HeapInuse)/1e6, float64(ms.TotalAlloc)/1e6, float64(ms.Sys)/1e6)
	t.Logf("RESULT files_on_disk=%d", files)

	// Restart and resume: bootstrap the same session in a second runner
	// (store open, event index rebuild, per-agent record scan), then
	// reconcile the wake-up queues.
	rBegin := time.Now()
	r2 := newRunner(t, dir, testRunnerOpts{
		agents:       names,
		backends:     backends,
		sessionID:    r.SessionID(),
		retryBackoff: time.Millisecond,
		private:      true,
	})
	bootstrap := time.Since(rBegin)
	recBegin := time.Now()
	if err := r2.Hub().Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconcile := time.Since(recBegin)
	t.Logf("RESULT resume_bootstrap=%s resume_reconcile=%s", bootstrap.Round(time.Millisecond), reconcile.Round(time.Millisecond))
	r2.RequestShutdown()
}

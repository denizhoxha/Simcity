package agents_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"corridor/agents"
	"corridor/llm"
	"corridor/types"
)

// The rooms tests share the declaration of roomRooms in rooms_test.go:
// Ada bridges cabinet and security; Bo is cabinet-only, Cy
// security-only, the lobby is empty.

// recordingBackend is the model-free backend of the rooms tests: it
// records every call's prompts, answers the first len(says) decision
// calls with the given say texts (optionally into a room) and every
// later one with a long voluntary sleep, and answers consolidation
// requests with a valid note citing the first event of the window it
// was handed.
type recordingBackend struct {
	mu       sync.Mutex
	name     string
	room     string   // the room of its says ("" = no room argument)
	rooms    []string // per-call rooms, cycled (the bridging agent's two rooms)
	says     []string // the say texts, one per early decision call
	calls    int
	user     []string
	sys      []string
	consWins []string // the consolidation requests, verbatim
}

func (b *recordingBackend) Complete(_ context.Context, system, user string) (*llm.Result, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if strings.Contains(user, agents.ConsolidationMarker) {
		b.consWins = append(b.consWins, user)
		var ids []string
		for _, line := range strings.Split(user, "\n") {
			if i := strings.Index(line, "- id="); i >= 0 {
				rest := line[i+len("- id="):]
				if j := strings.Index(rest, " "); j > 0 {
					ids = append(ids, rest[:j])
				}
			}
		}
		prov := "[]"
		if len(ids) > 0 {
			raw, _ := json.Marshal(ids[:1])
			prov = string(raw)
		}
		content := `{"summary":"note for the record","provenance":` + prov + `}`
		return &llm.Result{Content: content, Usage: llm.Usage{InputTokens: len(user) / 4, OutputTokens: len(content) / 4}, Latency: time.Millisecond, Model: "rec"}, nil
	}
	b.calls++
	b.user = append(b.user, user)
	b.sys = append(b.sys, system)
	var content string
	if b.calls <= len(b.says) {
		text := b.says[b.calls-1]
		room := b.room
		if len(b.rooms) > 0 {
			room = b.rooms[(b.calls-1)%len(b.rooms)]
		}
		if room != "" {
			content = `{"schema_version":2,"action":"say","room":"` + room + `","text":"` + text + `"}`
		} else {
			content = `{"schema_version":2,"action":"say","text":"` + text + `"}`
		}
	} else {
		content = waitAction(3600000)
	}
	return &llm.Result{Content: content, Usage: llm.Usage{InputTokens: len(user) / 4, OutputTokens: len(content) / 4}, Latency: time.Millisecond, Model: "rec"}, nil
}

func (b *recordingBackend) Capabilities() llm.Capabilities {
	return llm.Capabilities{UsageReporting: true}
}

func (b *recordingBackend) Config() llm.Config { return llm.Config{Model: "rec"} }

func (b *recordingBackend) prompts() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string{}, b.user...)
}

func (b *recordingBackend) systems() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string{}, b.sys...)
}

func (b *recordingBackend) consolidationWindows() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string{}, b.consWins...)
}

// runRoomsSession boots the session, lets the scripted chains run, then
// shuts the session down gracefully (it stays resumable) and returns
// the runner for post-run inspection.
func runRoomsSession(t *testing.T, dir string, backends map[string]llm.Backend, opts testRunnerOpts) *agents.Runner {
	t.Helper()
	opts.backends = backends
	opts.rooms = roomRooms(t)
	if opts.retryBackoff == 0 {
		opts.retryBackoff = time.Millisecond
	}
	r := newRunner(t, dir, opts)
	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(context.Background()) }()
	time.Sleep(1500 * time.Millisecond)
	r.RequestShutdown()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("graceful shutdown did not finish within 30s")
	}
	return r
}

// Isolation: no prompt of an agent contains text from a room it is not
// in — while the same session proves the agent's OWN room's traffic is
// present, so the absence is meaningful. The bridging agent sees both
// rooms and speaks in both.
func TestRoomPromptIsolation(t *testing.T) {
	dir := t.TempDir()
	bo := &recordingBackend{name: "Bo", room: "cabinet", says: []string{"the cabinet ledger is at violet-77"}}
	cy := &recordingBackend{name: "Cy", room: "security", says: []string{"the depot watch rotates at midnight-42"}}
	ada := &recordingBackend{name: "Ada", rooms: []string{"cabinet", "security"}, says: []string{"bridging hello from Ada", "bridging again from Ada"}}

	r := runRoomsSession(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo, "Cy": cy}, testRunnerOpts{
		agents:  []string{"Ada", "Bo", "Cy"},
		private: true,
	})

	// Bo: cabinet-only. His prompts carry the cabinet's traffic (his own
	// message among it) and NEVER the security room's text or heading.
	boPrompts := bo.prompts()
	if len(boPrompts) < 2 {
		t.Fatalf("Bo made %d calls, want at least 2 (a session-start cycle and an event wake)", len(boPrompts))
	}
	sawCabinet := false
	for _, p := range boPrompts {
		if strings.Contains(p, "violet-77") && strings.Contains(p, "### Room cabinet") {
			sawCabinet = true
		}
		if strings.Contains(p, "midnight-42") || strings.Contains(p, "### Room security") {
			t.Fatalf("security traffic leaked into Bo's prompt:\n%s", p)
		}
	}
	if !sawCabinet {
		t.Fatal("Bo's prompts never showed the cabinet room's traffic — the leak check would be vacuous")
	}

	// Cy: security-only, mirrored.
	sawSecurity := false
	for _, p := range cy.prompts() {
		if strings.Contains(p, "### Room security") {
			sawSecurity = true
		}
		if strings.Contains(p, "violet-77") || strings.Contains(p, "### Room cabinet") {
			t.Fatalf("cabinet traffic leaked into Cy's prompt:\n%s", p)
		}
	}
	if !sawSecurity {
		t.Fatal("Cy's prompts never showed the security room's traffic")
	}

	// The bridging agent: her LAST prompt carries both rooms' subsections
	// (it is assembled after the last wake, and every committed room
	// event is in it), and her system prompt names both rooms.
	adaPrompts := ada.prompts()
	if len(adaPrompts) == 0 {
		t.Fatal("the bridging agent never cycled")
	}
	last := adaPrompts[len(adaPrompts)-1]
	if !strings.Contains(last, "### Room cabinet") || !strings.Contains(last, "### Room security") {
		t.Fatalf("the bridging agent's last prompt lacks a room subsection:\n%s", last)
	}
	if !strings.Contains(ada.systems()[0], "You are in the rooms: cabinet, security") {
		t.Fatalf("bridging agent's system prompt lacks the rooms section:\n%s", ada.systems()[0])
	}

	// Bridging: Ada spoke in BOTH rooms — one message on each room's
	// stream, durable.
	ctx := context.Background()
	obs := r.Hub().Observer()
	cabinet, err := obs.AllEvents(ctx, types.RoomStream("cabinet"), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	security, err := obs.AllEvents(ctx, types.RoomStream("security"), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	adaSaid := func(evs []types.Event) bool {
		for _, ev := range evs {
			if ev.Actor == "Ada" && ev.EventType == types.EventMessage {
				return true
			}
		}
		return false
	}
	if !adaSaid(cabinet) {
		t.Fatal("the bridging agent never spoke in the cabinet")
	}
	if !adaSaid(security) {
		t.Fatal("the bridging agent never spoke in security")
	}
}

// Consolidation isolation: Bo's consolidation window covers exactly
// what Bo can read — his room's events and nothing of the security
// room — and the note he stores cites only window events.
func TestRoomConsolidationIsolation(t *testing.T) {
	dir := t.TempDir()
	const securitySecret = "the depot watch rotates at midnight-42"
	// A small window with a hair-trigger consolidation threshold, and a
	// long cabinet message (under the 8000-char say cap) that Bo's next
	// cycle cannot fit: the overflow consolidates.
	longCabinet := strings.Repeat("the ledger entry reads: vault violet-77 carries the quarterly totals. ", 100)
	bo := &recordingBackend{name: "Bo", room: "cabinet", says: []string{longCabinet}}
	cy := &recordingBackend{name: "Cy", room: "security", says: []string{securitySecret}}
	// Ada's cabinet ping wakes Bo, whose next cycle cannot fit the
	// traffic and consolidates.
	ada := &recordingBackend{name: "Ada", rooms: []string{"cabinet"}, says: []string{"ping from Ada"}}

	pb := agents.DefaultPromptBudget()
	pb.TotalTokens = 2500
	pb.ConsolidateAbove = 10

	r := runRoomsSession(t, dir, map[string]llm.Backend{"Ada": ada, "Bo": bo, "Cy": cy}, testRunnerOpts{
		agents:       []string{"Ada", "Bo", "Cy"},
		private:      true,
		retryBackoff: time.Millisecond,
		promptBudget: &pb,
	})

	windows := bo.consolidationWindows()
	if len(windows) == 0 {
		t.Fatal("Bo never consolidated although his budget overflowed")
	}
	for _, w := range windows {
		if strings.Contains(w, "midnight-42") || strings.Contains(w, "room:security") {
			t.Fatalf("security traffic entered Bo's consolidation window:\n%s", w)
		}
	}
	if !strings.Contains(windows[0], "violet-77") || !strings.Contains(windows[0], "room:cabinet") {
		t.Fatalf("Bo's first window lacks his own room's traffic:\n%s", windows[0])
	}

	// The stored note cites only events the window showed.
	ctx := context.Background()
	entries, err := r.Hub().ListMemories(ctx, "Bo")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no note was stored after Bo's consolidation")
	}
	windowIDs := map[string]bool{}
	for _, w := range windows {
		for _, line := range strings.Split(w, "\n") {
			if i := strings.Index(line, "- id="); i >= 0 {
				rest := line[i+len("- id="):]
				if j := strings.Index(rest, " "); j > 0 {
					windowIDs[rest[:j]] = true
				}
			}
		}
	}
	for _, e := range entries {
		for _, id := range e.Provenance {
			if !windowIDs[id] {
				t.Fatalf("note %s cites %s, which no consolidation window of Bo's showed", e.MemoryID, id)
			}
		}
	}
}

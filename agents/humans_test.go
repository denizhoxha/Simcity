package agents_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"corridor/inbox"
	"corridor/llm"
	"corridor/types"
)

// writeInbox drops an action file into the human's inbox the way the app
// does: a hidden temporary name, renamed into place.
func writeInbox(t *testing.T, dir, name string, action map[string]any) {
	t.Helper()
	data, _ := json.Marshal(action)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "."+name+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

func (b *recordingBackend) systemPrompts() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string{}, b.sys...)
}

func (b *recordingBackend) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func TestHumanSeatEndToEnd(t *testing.T) {
	dir := t.TempDir()
	ada := &recordingBackend{name: "Ada", says: []string{"Anna, what does Linz need tonight?"}}
	bo := &recordingBackend{name: "Bo"}
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada", "Bo"},
		backends: map[string]llm.Backend{"Ada": ada, "Bo": bo},
		private:  true,
		humans:   []types.HumanSeat{{Name: "Anna Berger", Role: "Mayor of Linz", WaitSeconds: 30}},
	})
	hub := r.Hub()
	errCh := make(chan error, 1)
	go func() { errCh <- r.Run(context.Background()) }()

	waitFor(t, 5*time.Second, "the address opens a wait", func() bool { return len(hub.OpenWaits()) == 1 })
	waitFor(t, 5*time.Second, "Bo's kickoff cycle", func() bool { return bo.callCount() >= 1 })
	time.Sleep(300 * time.Millisecond)
	boBefore := bo.callCount()

	// The session does not end while the human is seated, even though
	// every agent is asleep.
	time.Sleep(300 * time.Millisecond)
	if st, _ := hub.SessionStatus(); st == types.SessionCompleted {
		t.Fatal("the session completed while the human was seated")
	}
	if bo.callCount() != boBefore {
		t.Fatal("Bo was cycled while the room waited")
	}

	box := inbox.Dir(hub.SessionDir(), "Anna Berger")
	writeInbox(t, box, "a1.json", map[string]any{"id": "a1", "action": "say", "text": "Hospitals first, then the water works."})
	waitFor(t, 5*time.Second, "the answer closes the wait", func() bool { return len(hub.OpenWaits()) == 0 })
	waitFor(t, 5*time.Second, "the answer wakes Bo", func() bool { return bo.callCount() > boBefore })

	prompts := bo.prompts()
	last := prompts[len(prompts)-1]
	if !strings.Contains(last, "Hospitals first, then the water works.") {
		t.Fatalf("Bo's prompt lacks the human's answer:\n%s", last)
	}
	sys := bo.systemPrompts()[0]
	if !strings.Contains(sys, "Anna Berger (human participant; Mayor of Linz)") || !strings.Contains(sys, "takes part in person") {
		t.Fatalf("disclosed system prompt lacks the human marking:\n%s", sys)
	}

	writeInbox(t, box, "a2.json", map[string]any{"id": "a2", "action": "stop"})
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the session did not end after the human left")
	}
	if st, _ := hub.SessionStatus(); st != types.SessionCompleted {
		t.Fatalf("session state = %s, want COMPLETED", st)
	}
	m := r.MetricsSnapshot().Human
	if m == nil || m.Actions["say"] != 1 || m.Actions["stop"] != 1 || m.WaitsAnswered != 1 {
		t.Fatalf("human metrics = %+v", m)
	}
	if r.MetricsSnapshot().LLMCalls != ada.callCount()+bo.callCount() {
		t.Fatal("human actions were counted as model calls")
	}
}

func TestCamouflagedHumanIsNotMarked(t *testing.T) {
	dir := t.TempDir()
	ada := &recordingBackend{name: "Ada", says: []string{"Anna, your view?"}}
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada"},
		backends: map[string]llm.Backend{"Ada": ada},
		humans:   []types.HumanSeat{{Name: "Anna Berger", Role: "Mayor of Linz", Disclosure: types.DisclosureCamouflaged, WaitSeconds: 1}},
	})
	hub := r.Hub()
	go func() { _ = r.Run(context.Background()) }()
	waitFor(t, 5*time.Second, "the wait opens", func() bool { return len(hub.OpenWaits()) == 1 })
	waitFor(t, 5*time.Second, "the wait times out and wakes Ada", func() bool { return ada.callCount() >= 2 })
	for _, p := range append(ada.systemPrompts(), ada.prompts()...) {
		low := strings.ToLower(p)
		if strings.Contains(low, "human") || strings.Contains(p, "Mayor of Linz") || strings.Contains(low, "waiting for") {
			t.Fatalf("a camouflaged prompt gives the person away:\n%s", p)
		}
	}
	if !strings.Contains(ada.systemPrompts()[0], "## Participants\n- Anna Berger\n") {
		t.Fatalf("the camouflaged human is not listed like a participant:\n%s", ada.systemPrompts()[0])
	}
	box := inbox.Dir(hub.SessionDir(), "Anna Berger")
	writeInbox(t, box, "bye.json", map[string]any{"id": "bye", "action": "stop"})
	waitFor(t, 20*time.Second, "the session ends", func() bool {
		st, _ := hub.SessionStatus()
		return st == types.SessionCompleted
	})
}

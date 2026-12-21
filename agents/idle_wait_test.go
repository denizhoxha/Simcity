package agents_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"corridor/agents"
	"corridor/llm"
)

// idleBackend answers every decision with a wait without a sleep and
// counts the calls.
type idleBackend struct {
	mu    sync.Mutex
	calls int
}

func (b *idleBackend) Complete(_ context.Context, _, _ string) (*llm.Result, error) {
	b.mu.Lock()
	b.calls++
	b.mu.Unlock()
	return &llm.Result{Content: waitAction(0), Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}, Latency: time.Millisecond, Model: "idle"}, nil
}
func (b *idleBackend) Capabilities() llm.Capabilities { return llm.Capabilities{UsageReporting: true} }
func (b *idleBackend) Config() llm.Config             { return llm.Config{Model: "idle"} }
func (b *idleBackend) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func TestRepeatedIdleWaitsBackOff(t *testing.T) {
	dir := t.TempDir()
	idle := &idleBackend{}
	cfg := agents.RunnerConfig{
		DataDir:            dir,
		Topic:              "idle waits",
		Personas:           personas("Ada", "Bo"),
		Backends:           map[string]llm.Backend{"Ada": idle, "Bo": llm.NewScripted(llm.Config{}, llm.ScriptedResponse{Content: waitAction(3600000)})},
		SkipLLMCheck:       true,
		RetryBackoff:       20 * time.Millisecond,
		FallbackBackoffCap: 400 * time.Millisecond,
	}
	r, err := agents.NewRunner(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = r.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	// Over 1.5 s an immediate self-wake loop would make hundreds of
	// calls; with the backoff (20, 40, 80, 160, 320, 400 ms …) it is a
	// handful.
	time.Sleep(1500 * time.Millisecond)
	n := idle.count()
	if n < 3 || n > 12 {
		t.Fatalf("idle agent made %d decision calls in 1.5 s, want a few (3..12)", n)
	}

	// A real event still wakes it at once, whatever the backoff.
	before := idle.count()
	if _, _, err := r.Hub().InjectIntervention(context.Background(), "test", "ext-1", "news for the room", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 300*time.Millisecond, "the event wakes the idle agent", func() bool { return idle.count() > before })
}

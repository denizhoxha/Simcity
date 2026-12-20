package agents_test

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"corridor/agents"
	"corridor/llm"
	"corridor/types"
)

// Golden regression fixture (goal-based ending work order, verification):
// a session WITHOUT a goal must keep producing byte-identical prompts and
// event streams across feature changes. The fixture was generated on the
// pre-change build; run with -update to regenerate deliberately.

var updateGolden = flag.Bool("update-golden", false, "regenerate testdata/no_goal_golden.json")

type goldenCall struct {
	System string `json:"system"`
	User   string `json:"user"`
}

type goldenEvent struct {
	Seq       int64   `json:"stream_seq"`
	Actor     string  `json:"actor"`
	EventType string  `json:"event_type"`
	Text      string  `json:"text,omitempty"`
	Key       string  `json:"key,omitempty"`
	Value     string  `json:"value,omitempty"`
	Stub      string  `json:"stub,omitempty"`
	To        string  `json:"to,omitempty"`
	Source    string  `json:"source,omitempty"`
	IntText   string  `json:"intervention_text,omitempty"`
	Reason    string  `json:"reason,omitempty"`
	Scope     string  `json:"scope,omitempty"`
	From      string  `json:"from,omitempty"`
	ToState   string  `json:"to_state,omitempty"`
}

// tsRe matches the RFC3339 timestamps embedded in transcript lines; they
// are normalized so the fixture is reproducible across runs.
var tsRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z`)

type goldenFixture struct {
	Calls   map[string][]goldenCall `json:"calls"`
	Events  []goldenEvent           `json:"events"`
	States  map[string]string       `json:"agent_states"`
	EndInfo struct {
		State  string `json:"session_state"`
		Reason string `json:"end_reason"`
	} `json:"session_end"`
}

// goldenScenario is a deterministic single-agent session: every cycle is
// triggered by the agent's own self-wake, so the prompt sequence is fully
// determined by the script (no wake-order race).
func goldenScenario(t *testing.T, dir string) (*agents.Runner, *llm.Scripted) {
	t.Helper()
	ada := llm.NewScripted(llm.Config{Model: "golden"},
		llm.ScriptedResponse{Content: sayAction("Golden message one.")},
		llm.ScriptedResponse{Content: waitAction(0)}, // self-wake
		llm.ScriptedResponse{Content: sayAction("Golden message two.")},
		llm.ScriptedResponse{Content: waitAction(0)}, // self-wake
		llm.ScriptedResponse{Content: stopAction()},
	)
	r := newRunner(t, dir, testRunnerOpts{
		agents:   []string{"Ada"},
		backends: map[string]llm.Backend{"Ada": ada},
	})
	return r, ada
}

func collectGolden(t *testing.T, r *agents.Runner, ada *llm.Scripted) goldenFixture {
	t.Helper()
	var g goldenFixture
	g.Calls = map[string][]goldenCall{}
	var calls []goldenCall
	for _, c := range ada.Calls() {
		if strings.Contains(c.User, agents.ConsolidationMarker) {
			continue // end-pass consolidation calls are not decision prompts
		}
		calls = append(calls, goldenCall{System: tsRe.ReplaceAllString(c.System, "<ts>"), User: tsRe.ReplaceAllString(c.User, "<ts>")})
	}
	g.Calls["Ada"] = calls

	ctx := context.Background()
	hub := r.Hub()
	for _, stream := range []types.StreamID{types.StreamPublic, types.StreamState, types.StreamInterventions} {
		evs, err := hub.Observer().AllEvents(ctx, stream, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range evs {
			ge := goldenEvent{Seq: ev.StreamSeq, Actor: ev.Actor, EventType: string(ev.EventType)}
			switch ev.EventType {
			case types.EventMessage:
				pl, _ := types.DecodeMessage(ev.Payload)
				ge.Text = pl.Text
			case types.EventStateChange:
				pl, _ := types.DecodeStateChange(ev.Payload)
				ge.Key = pl.Key
				ge.Value = string(pl.Value)
			case types.EventPrivateNoteStub, types.EventPrivateWhisperStub:
				pl, _ := types.DecodeNoteStub(ev.Payload)
				ge.Stub = pl.Stub
				ge.To = pl.To
			case types.EventIntervention:
				pl, _ := types.DecodeIntervention(ev.Payload)
				ge.Source = pl.Source
				ge.IntText = pl.Text
			case types.EventLifecycle:
				pl, _ := types.DecodeLifecycle(ev.Payload)
				ge.Scope = pl.Scope
				ge.From = pl.From
				ge.ToState = pl.To
				ge.Reason = pl.Reason
			}
			g.Events = append(g.Events, ge)
		}
	}
	g.States = map[string]string{}
	for name, st := range hub.AgentStates() {
		g.States[name] = string(st)
	}
	st, reason := hub.SessionStatus()
	g.EndInfo.State = string(st)
	g.EndInfo.Reason = reason
	return g
}

func TestNoGoalGoldenRegression(t *testing.T) {
	path := filepath.Join("testdata", "no_goal_golden.json")
	dir := t.TempDir()
	r, ada := goldenScenario(t, dir)
	if err := runWithTimeout(t, r, 30_000_000_000); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := collectGolden(t, r, ada)
	data, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	if *updateGolden {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("golden fixture written to %s", path)
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden fixture (run with -update-golden to create): %v", err)
	}
	if string(want) != string(data) {
		t.Fatalf("no-goal session output drifted from the golden fixture\n--- got ---\n%s\n--- want ---\n%s", truncate(string(data), 4000), truncate(string(want), 4000))
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "\n... (truncated)"
}
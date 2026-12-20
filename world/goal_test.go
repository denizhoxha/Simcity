package world_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"corridor/queue"
	"corridor/types"
	"corridor/world"
)

func bootstrapWithGoal(t *testing.T, goal *types.GoalInput, agents ...string) (*world.Hub, string) {
	t.Helper()
	dir := t.TempDir()
	q := queue.New()
	opts := world.BootstrapOptions{
		DataDir:        dir,
		Topic:          "goal test",
		Agents:         agents,
		ConflictPolicy: world.PolicyLWW,
		PromptVersion:  "test-v1",
		Goal:           goal,
	}
	hub, created, err := world.BootstrapSession(context.Background(), opts, q)
	if err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}
	if !created {
		t.Fatal("expected a created session")
	}
	return hub, dir
}

func readSessionConfig(t *testing.T, dir string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, sessionIDOf(t, dir), "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// A session without a goal writes no "goal" field and behaves as before.
func TestNoGoalSessionWritesNoGoalField(t *testing.T) {
	hub, dir := bootstrap(t, "Ada", "Bo")
	m := readSessionConfig(t, dir)
	if _, ok := m["goal"]; ok {
		t.Fatalf("session.json carries a goal field without a goal: %v", m["goal"])
	}
	if hub.Config().Goal != nil {
		t.Fatal("hub reports a goal")
	}
}

// The resolved goal (majority of 7 = 4) round-trips through session.json;
// a resume reads it back unchanged.
func TestGoalRoundTripAndMajorityResolution(t *testing.T) {
	goal := types.GoalInput{
		Key:              "decision",
		OneOf:            []json.RawMessage{json.RawMessage(`"province"`), json.RawMessage(`"all-at-once"`)},
		EndorsementsSpec: "majority",
	}
	agents := []string{"A1", "A2", "A3", "A4", "A5", "A6", "A7"}
	hub, dir := bootstrapWithGoal(t, &goal, agents...)
	cfg := hub.Config()
	if cfg.Goal == nil || cfg.Goal.Endorsements != 4 {
		t.Fatalf("goal = %+v, want endorsements 4 (majority of 7)", cfg.Goal)
	}
	if cfg.Goal.ClosingTurns != 1 || cfg.Goal.HoldEvents != 0 || !cfg.Goal.Visible {
		t.Fatalf("defaults wrong: %+v", cfg.Goal)
	}
	m := readSessionConfig(t, dir)
	gm, ok := m["goal"].(map[string]any)
	if !ok || gm["key"] != "decision" {
		t.Fatalf("session.json goal = %v", m["goal"])
	}
	if n, _ := gm["endorsements"].(float64); n != 4 {
		t.Fatalf("stored endorsements = %v", gm["endorsements"])
	}

	// Resume: the stored goal is authoritative.
	hub2, err := bootstrapResume(t, dir)
	if err != nil {
		t.Fatal(err)
	}
	g2 := hub2.Config().Goal
	if g2 == nil || g2.Endorsements != 4 || len(g2.OneOf) != 2 {
		t.Fatalf("resumed goal = %+v", g2)
	}
}

// Invalid goal inputs fail at creation with a clear error.
func TestGoalValidationAtBootstrap(t *testing.T) {
	// no condition form.
	bad := types.GoalInput{Key: "decision"}
	if _, _, err := world.BootstrapSession(context.Background(), world.BootstrapOptions{
		DataDir: t.TempDir(), Topic: "bad goal", Agents: []string{"Ada", "Bo"}, Goal: &bad,
	}, queue.New()); err == nil {
		t.Fatal("goal without a condition accepted")
	}
	// endorsements above the agent count.
	tooMany := types.SimpleGoal("decision", "x")
	tooMany.EndorsementsSpec = "3"
	if _, _, err := world.BootstrapSession(context.Background(), world.BootstrapOptions{
		DataDir: t.TempDir(), Topic: "bad goal", Agents: []string{"Ada", "Bo"}, Goal: &tooMany,
	}, queue.New()); err == nil {
		t.Fatal("endorsements above agent count accepted")
	}
	// A stored goal that violates the rules fails on resume too.
	dir := t.TempDir()
	good := types.GoalInput{Key: "decision", Exists: true, EndorsementsSpec: "all"}
	if _, _, err := world.BootstrapSession(context.Background(), world.BootstrapOptions{
		DataDir: dir, Topic: "t", SessionID: "s1", Agents: []string{"Ada", "Bo"}, Goal: &good,
	}, queue.New()); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "s1", "session.json")
	data, _ := os.ReadFile(cfgPath)
	corrupt := strings.Replace(string(data), `"endorsements": 2`, `"endorsements": 9`, 1)
	if corrupt == string(data) {
		t.Skip("session.json layout changed; adjust the corruption anchor")
	}
	if err := os.WriteFile(cfgPath, []byte(corrupt), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := world.BootstrapSession(context.Background(), world.BootstrapOptions{
		DataDir: dir, Topic: "t", SessionID: "s1",
	}, queue.New()); err == nil {
		t.Fatal("corrupt stored goal accepted on resume")
	}
}

// The simple form: -goal 'key=value' is a string equality with
// endorsements 1 available explicitly.
func TestSimpleGoalForm(t *testing.T) {
	in := types.SimpleGoal("decision", "ratified")
	in.EndorsementsSpec = "1"
	hub, _ := bootstrapWithGoal(t, &in, "Ada", "Bo")
	g := hub.Config().Goal
	if g == nil || g.Endorsements != 1 || string(g.Equals) != `"ratified"` {
		t.Fatalf("goal = %+v", g)
	}
	if !g.Allows(json.RawMessage(`"ratified"`)) || g.Allows(json.RawMessage(`"other"`)) {
		t.Fatal("simple form equality broken")
	}
}

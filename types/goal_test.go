package types_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"corridor/types"
)

func agentsOf(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "Agent" + string(rune('A'+i))
	}
	return out
}

func intPtr(n int) *int    { return &n }
func boolPtr(b bool) *bool { return &b }

// Majority is strictly more than half: 7 -> 4, 6 -> 4 (owner decision 2).
func TestMajorityCounts(t *testing.T) {
	if n := types.MajorityEndorsements(agentsOf(7)); n != 4 {
		t.Fatalf("majority of 7 = %d, want 4", n)
	}
	if n := types.MajorityEndorsements(agentsOf(6)); n != 4 {
		t.Fatalf("majority of 6 = %d, want 4", n)
	}
	if n := types.MajorityEndorsements(agentsOf(1)); n != 1 {
		t.Fatalf("majority of 1 = %d, want 1", n)
	}
	if n := types.MajorityEndorsements(agentsOf(3)); n != 2 {
		t.Fatalf("majority of 3 = %d, want 2", n)
	}
}

func TestResolveDefaults(t *testing.T) {
	in := types.SimpleGoal("decision", "ratified")
	g, err := in.Resolve(agentsOf(7))
	if err != nil {
		t.Fatal(err)
	}
	// Owner decisions: endorsements default majority, closing_turns 1,
	// hold_events 0, visible true.
	if g.Endorsements != 4 || g.ClosingTurns != 1 || g.HoldEvents != 0 || !g.Visible {
		t.Fatalf("defaults = %+v", g)
	}
	if string(g.Equals) != `"ratified"` {
		t.Fatalf("equals = %s", g.Equals)
	}
	// endorsements: 1 keeps the simple form.
	g2, err := func() (types.GoalConfig, error) {
		in := types.SimpleGoal("decision", "ratified")
		in.EndorsementsSpec = "1"
		return in.Resolve(agentsOf(7))
	}()
	if err != nil || g2.Endorsements != 1 {
		t.Fatalf("explicit 1: %+v %v", g2, err)
	}
	// "all" resolves to the agent count.
	in3 := types.GoalInput{Key: "decision", Exists: true, EndorsementsSpec: "all"}
	g3, err := in3.Resolve(agentsOf(7))
	if err != nil || g3.Endorsements != 7 {
		t.Fatalf("all: %+v %v", g3, err)
	}
}

func TestGoalValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		in   types.GoalInput
		want string // substring of the error, "" = must succeed
	}{
		{"empty key", types.GoalInput{Key: "", Exists: true}, "empty"},
		{"no condition", types.GoalInput{Key: "decision"}, "exactly one"},
		{"two conditions", types.GoalInput{Key: "decision", Exists: true, Equals: json.RawMessage(`"x"`)}, "exactly one"},
		{"three conditions", types.GoalInput{Key: "d", Exists: true, Equals: json.RawMessage(`"x"`), OneOf: []json.RawMessage{json.RawMessage(`1`)}}, "exactly one"},
		{"slash in key", types.GoalInput{Key: "a/b", Exists: true}, "\"/\""},
		{"endorse namespace collision", types.GoalInput{Key: "decision/endorse/Ada", Exists: true}, "reserved"},
		{"bad charset", types.GoalInput{Key: "deci sion", Exists: true}, "may only contain"},
		{"negative hold", types.GoalInput{Key: "d", Exists: true, HoldEvents: -1}, "negative"},
		{"negative closing", types.GoalInput{Key: "d", Exists: true, ClosingTurns: intPtr(-1)}, "negative"},
	}
	for _, c := range cases {
		_, err := c.in.Resolve(agentsOf(7))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.want)
		}
	}
	// endorsements below 1 or above the agent count.
	in := types.SimpleGoal("decision", "x")
	in.EndorsementsSpec = "0"
	if _, err := in.Resolve(agentsOf(7)); err == nil {
		t.Error("endorsements 0 accepted")
	}
	in.EndorsementsSpec = "8"
	if _, err := in.Resolve(agentsOf(7)); err == nil {
		t.Error("endorsements 8 of 7 accepted")
	}
	in.EndorsementsSpec = "bogus"
	if _, err := in.Resolve(agentsOf(7)); err == nil {
		t.Error("endorsements bogus accepted")
	}
}

func TestParseGoalFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "goal.json")
	body := `{"key":"decision","one_of":["province","all-at-once"],"endorsements":"majority","hold_events":0,"closing_turns":1,"visible":true}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	in, err := types.ParseGoalInput(data)
	if err != nil {
		t.Fatal(err)
	}
	g, err := in.Resolve(agentsOf(7))
	if err != nil {
		t.Fatal(err)
	}
	if g.Key != "decision" || len(g.OneOf) != 2 || g.Endorsements != 4 || g.ClosingTurns != 1 || !g.Visible {
		t.Fatalf("resolved = %+v", g)
	}
	// numeric endorsements, missing fields, and errors.
	in2, err := types.ParseGoalInput([]byte(`{"key":"k","exists":true,"endorsements":2}`))
	if err != nil {
		t.Fatal(err)
	}
	g2, err := in2.Resolve(agentsOf(3))
	if err != nil || g2.Endorsements != 2 || g2.ClosingTurns != 1 || !g2.Visible {
		t.Fatalf("numeric: %+v %v", g2, err)
	}
	if _, err := types.ParseGoalInput([]byte(`{"key":"k","exists":true,"endorsements":"lots"}`)); err == nil {
		t.Error("bad endorsements spec accepted")
	}
	if _, err := types.ParseGoalInput([]byte(`{"key":"k"}`)); err == nil {
		t.Error("no condition accepted")
	}
}

func TestAllowsAndCanonicalEquality(t *testing.T) {
	g := types.GoalConfig{Key: "decision", OneOf: []json.RawMessage{json.RawMessage(`"province"`), json.RawMessage(`"all-at-once"`)}, Endorsements: 4}
	if !g.Allows(json.RawMessage(`"province"`)) || !g.Allows(json.RawMessage(`"all-at-once"`)) {
		t.Fatal("one_of member rejected")
	}
	if g.Allows(json.RawMessage(`"other"`)) {
		t.Fatal("non-member accepted")
	}
	// Canonical equality: key order and whitespace do not matter.
	eq := types.GoalConfig{Key: "plan", Equals: json.RawMessage(`{"a":1,"b":[1,2]}`), Endorsements: 1}
	if !eq.Allows(json.RawMessage(`{ "b": [1,2], "a": 1 }`)) {
		t.Fatal("canonical-equal object rejected")
	}
	ex := types.GoalConfig{Key: "d", Exists: true, Endorsements: 1}
	if !ex.Allows(json.RawMessage(`null`)) || !ex.Allows(json.RawMessage(`42`)) {
		t.Fatal("exists rejects values")
	}
}

func TestEndorsementKeys(t *testing.T) {
	k := types.EndorsementKey("decision", "Ada")
	if k != "decision/endorse/Ada" || !types.IsEndorseNamespace(k) {
		t.Fatalf("key = %q", k)
	}
	gk, ag, ok := types.ParseEndorsementKey(k)
	if !ok || gk != "decision" || ag != "Ada" {
		t.Fatalf("parse = %q %q %v", gk, ag, ok)
	}
	if _, _, ok := types.ParseEndorsementKey("decision"); ok {
		t.Fatal("plain key parsed as endorsement")
	}
	if _, _, ok := types.ParseEndorsementKey("decision/endorse/"); ok {
		t.Fatal("empty agent parsed")
	}
	if _, _, ok := types.ParseEndorsementKey("/endorse/Ada"); ok {
		t.Fatal("empty goal key parsed")
	}
}

// Round-trip: the goal survives session config JSON, and a session
// without a goal writes no "goal" field (world-side check lives in
// world/goal_test.go; here the wire shape is pinned).
func TestGoalConfigRoundTrip(t *testing.T) {
	in := types.GoalInput{Key: "decision", Equals: json.RawMessage(`"ratified"`), EndorsementsSpec: "1", Visible: boolPtr(true), ClosingTurns: intPtr(1)}
	g, err := in.Resolve(agentsOf(4))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"hold_events"`) || strings.Contains(string(data), `"exists"`) {
		t.Fatalf("zero/unused fields should be omitted: %s", data)
	}
	var back types.GoalConfig
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.Key != g.Key || back.Endorsements != g.Endorsements || string(back.Equals) != string(g.Equals) {
		t.Fatalf("round-trip mismatch: %+v", back)
	}
}

package types

// Goal-based session ending (local-docs/goal_based_ending_spec.md,
// owner decisions 2026-12-20): an optional session goal — a condition on
// world state — is the third ending condition next to "all agents stopped"
// and a budget cap (R6.2 extension, amendment A-09).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// EndorseSeparator is the reserved endorsement namespace separator: an
// endorsement key is "<goal key>/endorse/<agent name>". The change_state
// key charset was extended with "/" for exactly this namespace (R2.3
// extension, amendment A-10); goal keys themselves may not contain "/".
const EndorseSeparator = "/endorse/"

// EndorseAll and EndorseMajority are the named endorsement resolutions.
const (
	EndorseAll      = "all"
	EndorseMajority = "majority"
)

// GoalConfig is the stored, resolved goal configuration (session.json).
// Endorsements is stored as a NUMBER: "majority"/"all" were resolved
// against the session's agent list at creation. Exactly one of Equals /
// OneOf / Exists is set.
type GoalConfig struct {
	Key          string            `json:"key"`
	Equals       json.RawMessage   `json:"equals,omitempty"`
	OneOf        []json.RawMessage `json:"one_of,omitempty"`
	Exists       bool              `json:"exists,omitempty"`
	Endorsements int               `json:"endorsements"`
	HoldEvents   int               `json:"hold_events,omitempty"`
	ClosingTurns int               `json:"closing_turns"`
	Visible      bool              `json:"visible"`
}

// GoalInput is the unresolved goal as given by the command line or a goal
// file; Resolve turns it into a GoalConfig against the agent list.
type GoalInput struct {
	Key              string
	Equals           json.RawMessage // nil = unset
	OneOf            []json.RawMessage
	Exists           bool
	EndorsementsSpec string // "", "all", "majority", or a number; "" = default (majority)
	EndorsementsNum  int    // explicit number (alternative to the spec string)
	HoldEvents       int
	ClosingTurns     *int  // nil = default 1 (owner decision 3)
	Visible          *bool // nil = default true (owner decision 4)
}

// EndorsementKey returns the reserved endorsement key of an agent for a
// goal key.
func EndorsementKey(goalKey, agent string) string {
	return goalKey + EndorseSeparator + agent
}

// IsEndorseNamespace reports whether key addresses the reserved
// endorsement namespace ("<something>/endorse/<agent>").
func IsEndorseNamespace(key string) bool {
	return strings.Contains(key, EndorseSeparator)
}

// ParseEndorsementKey splits an endorsement key into goal key and agent
// name. ok is false when the key is not a well-formed endorsement key.
func ParseEndorsementKey(key string) (goalKey, agent string, ok bool) {
	i := strings.Index(key, EndorseSeparator)
	if i <= 0 {
		return "", "", false
	}
	gk, ag := key[:i], key[i+len(EndorseSeparator):]
	if ag == "" || strings.Contains(ag, "/") {
		return "", "", false
	}
	return gk, ag, true
}

// MajorityEndorsements returns the majority count for n agents: strictly
// more than half (7 -> 4, 6 -> 4).
func MajorityEndorsements(agents []string) int {
	return len(agents)/2 + 1
}

// ValidateGoalKey enforces the goal key rules: 1..64 characters of
// [A-Za-z0-9_.-] (no "/"), and no collision with the reserved endorsement
// namespace.
func ValidateGoalKey(key string) error {
	if key == "" {
		return fmt.Errorf("types: goal key is empty")
	}
	if len(key) > 64 {
		return fmt.Errorf("types: goal key exceeds 64 characters")
	}
	if strings.Contains(key, "/") {
		return fmt.Errorf("types: goal key %q may not contain \"/\" (reserved endorsement namespace)", key)
	}
	for _, r := range key {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-') {
			return fmt.Errorf("types: goal key %q may only contain [A-Za-z0-9_.-]", key)
		}
	}
	if IsEndorseNamespace(key) {
		return fmt.Errorf("types: goal key %q collides with the reserved endorsement namespace", key)
	}
	return nil
}

// goalConditionCount returns how many of the three condition forms are
// set (must be exactly one).
func goalConditionCount(equals json.RawMessage, oneOf []json.RawMessage, exists bool) int {
	n := 0
	if len(equals) > 0 {
		n++
	}
	if len(oneOf) > 0 {
		n++
	}
	if exists {
		n++
	}
	return n
}

// Resolve applies the owner defaults (endorsements: majority,
// closing_turns: 1, hold_events: 0, visible: true) and validates the
// result against the session's agent list.
func (in GoalInput) Resolve(agents []string) (GoalConfig, error) {
	g := GoalConfig{
		Key:          in.Key,
		Equals:       canonicalize(in.Equals),
		OneOf:        canonicalizeList(in.OneOf),
		Exists:       in.Exists,
		HoldEvents:   in.HoldEvents,
		ClosingTurns: 1,
		Visible:      true,
	}
	if in.ClosingTurns != nil {
		g.ClosingTurns = *in.ClosingTurns
	}
	if in.Visible != nil {
		g.Visible = *in.Visible
	}
	n, err := ResolveEndorsements(in.EndorsementsSpec, in.EndorsementsNum, agents)
	if err != nil {
		return g, err
	}
	g.Endorsements = n
	if err := ValidateGoalConfig(&g, agents); err != nil {
		return g, err
	}
	return g, nil
}

// ResolveEndorsements resolves the endorsement count: an explicit number
// wins; otherwise the spec ("all", "majority" or a number string; empty =
// the owner default majority).
func ResolveEndorsements(spec string, explicit int, agents []string) (int, error) {
	if explicit > 0 {
		return explicit, nil
	}
	s := strings.TrimSpace(spec)
	if s == "" {
		s = EndorseMajority
	}
	switch strings.ToLower(s) {
	case EndorseAll:
		return len(agents), nil
	case EndorseMajority:
		return MajorityEndorsements(agents), nil
	}
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil || fmt.Sprintf("%d", n) != s {
		return 0, fmt.Errorf("types: unknown endorsements spec %q (want a number, \"all\" or \"majority\")", spec)
	}
	return n, nil
}

// ValidateGoalConfig enforces the goal rules on the stored form: a valid
// key, exactly one condition form, endorsements within [1, len(agents)],
// and non-negative counters.
func ValidateGoalConfig(g *GoalConfig, agents []string) error {
	if g == nil {
		return nil
	}
	if err := ValidateGoalKey(g.Key); err != nil {
		return err
	}
	if n := goalConditionCount(g.Equals, g.OneOf, g.Exists); n != 1 {
		return fmt.Errorf("types: goal must set exactly one of equals / one_of / exists (got %d)", n)
	}
	if len(g.OneOf) > 0 {
		for _, v := range g.OneOf {
			if len(v) == 0 {
				return fmt.Errorf("types: goal one_of member is empty")
			}
		}
	}
	if g.Endorsements < 1 || g.Endorsements > len(agents) {
		return fmt.Errorf("types: goal endorsements %d out of range [1, %d] (agent count)", g.Endorsements, len(agents))
	}
	if g.HoldEvents < 0 {
		return fmt.Errorf("types: goal hold_events must not be negative")
	}
	if g.ClosingTurns < 0 {
		return fmt.Errorf("types: goal closing_turns must not be negative")
	}
	return nil
}

// SimpleGoal is the simple form "-goal 'key=value'": the goal key equals
// the JSON string value.
func SimpleGoal(key, value string) GoalInput {
	v, _ := json.Marshal(value)
	return GoalInput{Key: key, Equals: v}
}

// goalInputJSON is the wire form of a goal file. "endorsements" accepts a
// number or one of "all" / "majority".
type goalInputJSON struct {
	Key          string             `json:"key"`
	Equals       *json.RawMessage   `json:"equals"`
	OneOf        *[]json.RawMessage `json:"one_of"`
	Exists       *bool              `json:"exists"`
	Endorsements json.RawMessage    `json:"endorsements"`
	HoldEvents   *int               `json:"hold_events"`
	ClosingTurns *int               `json:"closing_turns"`
	Visible      *bool              `json:"visible"`
}

// ParseGoalInput reads a goal file object.
func ParseGoalInput(data []byte) (GoalInput, error) {
	var in GoalInput
	var w goalInputJSON
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&w); err != nil {
		return in, fmt.Errorf("types: goal file: %w", err)
	}
	if dec.More() {
		return in, fmt.Errorf("types: goal file must contain exactly one JSON object")
	}
	in.Key = w.Key
	if w.Equals != nil {
		in.Equals = *w.Equals
	}
	if w.OneOf != nil {
		in.OneOf = *w.OneOf
	}
	if w.Exists != nil {
		in.Exists = *w.Exists
	}
	if w.HoldEvents != nil {
		in.HoldEvents = *w.HoldEvents
	}
	if w.ClosingTurns != nil {
		in.ClosingTurns = w.ClosingTurns
	}
	if w.Visible != nil {
		in.Visible = w.Visible
	}
	spec := strings.TrimSpace(string(w.Endorsements))
	spec = strings.Trim(spec, "\"")
	switch spec {
	case "":
		// default: majority (owner decision 2)
	case EndorseAll, EndorseMajority:
		in.EndorsementsSpec = spec
	default:
		var n int
		if _, err := fmt.Sscanf(spec, "%d", &n); err != nil || fmt.Sprintf("%d", n) != spec {
			return in, fmt.Errorf("types: goal file endorsements must be a number, \"all\" or \"majority\" (got %s)", spec)
		}
		in.EndorsementsNum = n
	}
	if err := in.ValidateShape(); err != nil {
		return in, err
	}
	return in, nil
}

// ValidateShape checks the goal key and the condition-form count before
// resolution (agent-count-dependent checks happen in Resolve).
func (in GoalInput) ValidateShape() error {
	if err := ValidateGoalKey(in.Key); err != nil {
		return err
	}
	if n := goalConditionCount(in.Equals, in.OneOf, in.Exists); n != 1 {
		return fmt.Errorf("types: goal must set exactly one of equals / one_of / exists (got %d)", n)
	}
	if in.HoldEvents < 0 {
		return fmt.Errorf("types: goal hold_events must not be negative")
	}
	if in.ClosingTurns != nil && *in.ClosingTurns < 0 {
		return fmt.Errorf("types: goal closing_turns must not be negative")
	}
	return nil
}

// Allows reports whether value satisfies the goal condition: exact JSON
// equality after canonical encoding for equals, membership for one_of,
// anything at all for exists.
func (g *GoalConfig) Allows(value json.RawMessage) bool {
	if g == nil {
		return false
	}
	if g.Exists {
		return true
	}
	if len(g.OneOf) > 0 {
		for _, m := range g.OneOf {
			if canonicalEqual(value, m) {
				return true
			}
		}
		return false
	}
	if len(g.Equals) > 0 {
		return canonicalEqual(value, g.Equals)
	}
	return false
}

// CanonicalJSON normalizes a JSON value: re-encoded with sorted object
// keys and no insignificant whitespace, so equality is semantic.
func CanonicalJSON(raw json.RawMessage) (json.RawMessage, bool) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	return out, true
}

func canonicalize(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	if c, ok := CanonicalJSON(raw); ok {
		return c
	}
	return raw
}

func canonicalizeList(list []json.RawMessage) []json.RawMessage {
	if len(list) == 0 {
		return nil
	}
	out := make([]json.RawMessage, 0, len(list))
	for _, v := range list {
		out = append(out, canonicalize(v))
	}
	return out
}

func canonicalEqual(a, b json.RawMessage) bool {
	ca, oka := CanonicalJSON(a)
	cb, okb := CanonicalJSON(b)
	return oka && okb && string(ca) == string(cb)
}

// ConditionText renders the goal condition in plain words (startup log
// and prompt section): e.g.
// decision one_of ["province", "all-at-once"].
func (g *GoalConfig) ConditionText() string {
	if g == nil {
		return ""
	}
	join := func(list []json.RawMessage) string {
		parts := make([]string, 0, len(list))
		for _, v := range list {
			parts = append(parts, string(v))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	switch {
	case g.Exists:
		return fmt.Sprintf("%s exists", g.Key)
	case len(g.OneOf) > 0:
		return fmt.Sprintf("%s one_of %s", g.Key, join(g.OneOf))
	default:
		return fmt.Sprintf("%s equals %s", g.Key, string(g.Equals))
	}
}

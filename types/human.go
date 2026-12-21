package types

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// A human seat is a session participant that is a person, not an LLM
// agent. It has a name and an optional role, sits in rooms like any
// agent, and acts through the session inbox instead of model calls. World
// rules (room membership, private messaging, endorsements, the goal
// majority) apply to it exactly as to an agent.

// Disclosure modes of a human seat.
const (
	// DisclosureDisclosed marks the person as human in agent prompts.
	DisclosureDisclosed = "disclosed"
	// DisclosureCamouflaged lists the person like an agent: nothing in an
	// agent prompt says a person is present. The session config and the
	// metrics still record who is human.
	DisclosureCamouflaged = "camouflaged"
)

// DefaultHumanWaitSeconds is how long a room waits for a human who was
// addressed by name before the conversation carries on.
const DefaultHumanWaitSeconds = 180

// MaxHumanWaitSeconds caps the configurable courtesy wait.
const MaxHumanWaitSeconds = 3600

// MaxHumans is the number of human seats a session may have.
const MaxHumans = 1

// HumanSeat is one human participant in session.json. Room membership is
// declared in the rooms configuration like any agent's; without one the
// human sits in the shared room.
type HumanSeat struct {
	Name       string `json:"name"`
	Role       string `json:"role,omitempty"`
	Disclosure string `json:"disclosure,omitempty"` // "disclosed" (default) | "camouflaged"
	// WaitSeconds is the courtesy wait after the human is addressed by
	// name in a room; 0 means the default.
	WaitSeconds int `json:"wait_seconds,omitempty"`
}

// Camouflaged reports whether agents are not told this participant is a
// person.
func (s HumanSeat) Camouflaged() bool { return s.Disclosure == DisclosureCamouflaged }

// Wait returns the courtesy wait duration.
func (s HumanSeat) Wait() time.Duration {
	if s.WaitSeconds <= 0 {
		return DefaultHumanWaitSeconds * time.Second
	}
	return time.Duration(s.WaitSeconds) * time.Second
}

// Normalize fills in the default disclosure.
func (s *HumanSeat) Normalize() {
	s.Name = strings.TrimSpace(s.Name)
	s.Role = strings.TrimSpace(s.Role)
	if s.Disclosure == "" {
		s.Disclosure = DisclosureDisclosed
	}
}

// ValidateHumans checks the human seats against the agent list: at most
// MaxHumans seats, a printable name that is unique among all participants
// and usable as a folder name, a known disclosure mode and a wait within
// bounds.
func ValidateHumans(humans []HumanSeat, agents []string) error {
	if len(humans) > MaxHumans {
		return fmt.Errorf("humans: a session has at most %d human seat (got %d)", MaxHumans, len(humans))
	}
	taken := map[string]bool{}
	for _, a := range agents {
		taken[a] = true
	}
	for _, h := range humans {
		if h.Name == "" {
			return fmt.Errorf("humans: a human seat needs a name")
		}
		if taken[h.Name] {
			return fmt.Errorf("humans: the name %q is already taken by another participant", h.Name)
		}
		taken[h.Name] = true
		if strings.ContainsAny(h.Name, "/\\") || strings.HasPrefix(h.Name, ".") {
			return fmt.Errorf("humans: the name %q may not contain slashes or start with a dot", h.Name)
		}
		for _, r := range h.Name {
			if r < 0x20 || r == 0x7f {
				return fmt.Errorf("humans: the name %q contains a control character", h.Name)
			}
		}
		switch h.Disclosure {
		case "", DisclosureDisclosed, DisclosureCamouflaged:
		default:
			return fmt.Errorf("humans: unknown disclosure %q (want %q or %q)", h.Disclosure, DisclosureDisclosed, DisclosureCamouflaged)
		}
		if h.WaitSeconds < 0 || h.WaitSeconds > MaxHumanWaitSeconds {
			return fmt.Errorf("humans: wait_seconds must be within [0, %d]", MaxHumanWaitSeconds)
		}
	}
	return nil
}

// HumanNames lists the names of the human seats.
func HumanNames(humans []HumanSeat) []string {
	out := make([]string, 0, len(humans))
	for _, h := range humans {
		out = append(out, h.Name)
	}
	return out
}

// HumanAction is one action file in a human's inbox
// (<session>/inbox/<human>/<id>.json): an id chosen by the writer, unique
// per action, and the action in the agents' vocabulary. The id makes the
// commit idempotent: the same file applied twice commits once.
type HumanAction struct {
	ID string `json:"id"`
	Action
}

// ParseHumanAction decodes an inbox file. The schema version defaults to
// the current action schema.
func ParseHumanAction(data []byte) (HumanAction, error) {
	var ha HumanAction
	if err := json.Unmarshal(data, &ha); err != nil {
		return ha, fmt.Errorf("humans: action file is not valid JSON: %w", err)
	}
	ha.ID = strings.TrimSpace(ha.ID)
	if ha.ID == "" {
		return ha, fmt.Errorf("humans: action file needs an id")
	}
	if len(ha.ID) > 128 || strings.ContainsAny(ha.ID, "/\\") {
		return ha, fmt.Errorf("humans: action id must be at most 128 characters without slashes")
	}
	if ha.SchemaVersion == 0 {
		ha.SchemaVersion = ActionSchemaVersion
	}
	return ha, nil
}

// HumanActionResult is written next to a processed inbox file (in done/
// or rejected/) so the app can show what happened.
type HumanActionResult struct {
	ID          string    `json:"id"`
	Action      Action    `json:"action"`
	Status      string    `json:"status"` // "applied" | "duplicate" | "rejected"
	Reason      string    `json:"reason,omitempty"`
	EventIDs    []string  `json:"event_ids,omitempty"`
	ProcessedAt time.Time `json:"processed_at"`
}

// Courtesy wait close reasons.
const (
	WaitAnswered = "answered"
	WaitPassed   = "passed"
	WaitTimedOut = "timed out"
	WaitLeft     = "left"
)

// WaitPayload is the payload of waiting_for and wait_closed events: who
// the room waits for, who addressed them, in which message, and until
// when. wait_closed adds the close reason.
type WaitPayload struct {
	Human      string    `json:"human"`
	Room       string    `json:"room"`
	AskedBy    string    `json:"asked_by"`
	AskEventID string    `json:"ask_event_id"`
	OpenedAt   time.Time `json:"opened_at"`
	Deadline   time.Time `json:"deadline"`
	Reason     string    `json:"reason,omitempty"`
}

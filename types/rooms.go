package types

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Static room declaration for a session. A room is a public stream with
// a member list: the existing public stream is the room "lobby", and
// every other room gets its own stream under events/rooms/<room>/. A
// session without a rooms declaration behaves as today: one shared room
// ("lobby"), every agent a member. Rooms are static: declared at session
// creation, stored in session.json, never changed during a session.

// LobbyRoomID is the room backed by the existing public stream.
const LobbyRoomID = "lobby"

// Default room caps, used when the rooms file omits them.
const (
	DefaultMaxMembersPerRoom = 12
	DefaultMaxRoomsPerAgent  = 3
)

// RoomDef declares one room and its members.
type RoomDef struct {
	ID      string   `json:"id"`
	Members []string `json:"members"`
}

// RoomsConfig is the static room declaration recorded in session.json.
type RoomsConfig struct {
	MaxMembersPerRoom  int       `json:"max_members_per_room"`
	MaxRoomsPerAgent   int       `json:"max_rooms_per_agent"`
	PrivateAcrossRooms bool      `json:"private_across_rooms"`
	Rooms              []RoomDef `json:"rooms"`
}

var roomIDRe = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// ParseRoomsConfig reads a rooms file and checks its structure: room
// ids within [a-z0-9_-]{1,32}, no duplicate room id, no duplicate member
// within a room, and positive caps when given. Consistency with the
// agent list (unknown members, caps against it, every agent in a room)
// is checked by ValidateRoomsConfig, which needs the session's agents.
func ParseRoomsConfig(data []byte) (*RoomsConfig, error) {
	var cfg RoomsConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("rooms: parse rooms file: %w", err)
	}
	if len(cfg.Rooms) == 0 {
		return nil, fmt.Errorf("rooms: the rooms file declares no rooms")
	}
	seen := map[string]bool{}
	for _, r := range cfg.Rooms {
		if !roomIDRe.MatchString(r.ID) {
			return nil, fmt.Errorf("rooms: room id %q must match [a-z0-9_-]{1,32}", r.ID)
		}
		if seen[r.ID] {
			return nil, fmt.Errorf("rooms: duplicate room id %q", r.ID)
		}
		seen[r.ID] = true
		memberSeen := map[string]bool{}
		for _, m := range r.Members {
			if memberSeen[m] {
				return nil, fmt.Errorf("rooms: room %q lists member %q twice", r.ID, m)
			}
			memberSeen[m] = true
		}
	}
	return &cfg, nil
}

// Normalize fills omitted caps with the documented defaults, so a stored
// config always carries effective numbers.
func (c *RoomsConfig) Normalize() {
	if c.MaxMembersPerRoom <= 0 {
		c.MaxMembersPerRoom = DefaultMaxMembersPerRoom
	}
	if c.MaxRoomsPerAgent <= 0 {
		c.MaxRoomsPerAgent = DefaultMaxRoomsPerAgent
	}
}

// ValidateRoomsConfig checks the declaration against the session's agent
// list: no unknown member, no room over the member cap, no agent over
// the room cap, and every agent in at least one room. The public stream
// is the room "lobby"; declaring it is optional (an absent lobby simply
// has no members).
func ValidateRoomsConfig(c *RoomsConfig, agents []string) error {
	agentSet := map[string]bool{}
	for _, a := range agents {
		agentSet[a] = true
	}
	roomsPerAgent := map[string]int{}
	for _, r := range c.Rooms {
		if len(r.Members) > c.MaxMembersPerRoom {
			return fmt.Errorf("rooms: room %q has %d members, over the cap of %d", r.ID, len(r.Members), c.MaxMembersPerRoom)
		}
		for _, m := range r.Members {
			if !agentSet[m] {
				return fmt.Errorf("rooms: room %q lists unknown agent %q", r.ID, m)
			}
			roomsPerAgent[m]++
		}
	}
	for _, a := range agents {
		if roomsPerAgent[a] > c.MaxRoomsPerAgent {
			return fmt.Errorf("rooms: agent %q is in %d rooms, over the cap of %d", a, roomsPerAgent[a], c.MaxRoomsPerAgent)
		}
		if roomsPerAgent[a] == 0 {
			return fmt.Errorf("rooms: agent %q is in no room", a)
		}
	}
	return nil
}

// AddMember adds a participant to declared rooms (ids trimmed; a room
// already listing the participant is left as is).
func (c *RoomsConfig) AddMember(name string, roomIDs []string) error {
	for _, id := range roomIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		found := false
		for i := range c.Rooms {
			if c.Rooms[i].ID != id {
				continue
			}
			found = true
			listed := false
			for _, m := range c.Rooms[i].Members {
				listed = listed || m == name
			}
			if !listed {
				c.Rooms[i].Members = append(c.Rooms[i].Members, name)
			}
		}
		if !found {
			return fmt.Errorf("rooms: unknown room %q", id)
		}
	}
	return nil
}

// SortedRoomIDs returns the declared room ids in sorted order.
func (c *RoomsConfig) SortedRoomIDs() []string {
	out := make([]string, 0, len(c.Rooms))
	for _, r := range c.Rooms {
		out = append(out, r.ID)
	}
	sort.Strings(out)
	return out
}

// MembersOf returns the declared members of one room (nil when the room
// is not declared — an absent lobby has no members).
func (c *RoomsConfig) MembersOf(roomID string) []string {
	for _, r := range c.Rooms {
		if r.ID == roomID {
			return r.Members
		}
	}
	return nil
}

// RoomsOfAgent returns the rooms an agent is declared in, sorted by id.
func (c *RoomsConfig) RoomsOfAgent(agent string) []string {
	var out []string
	for _, r := range c.Rooms {
		for _, m := range r.Members {
			if m == agent {
				out = append(out, r.ID)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// SharesRoomWith reports the first room (by id) two agents are both in.
func (c *RoomsConfig) SharesRoomWith(a, b string) (string, bool) {
	inB := map[string]bool{}
	for _, r := range c.Rooms {
		for _, m := range r.Members {
			if m == b {
				inB[r.ID] = true
				break
			}
		}
	}
	var shared []string
	for _, r := range c.Rooms {
		if !inB[r.ID] {
			continue
		}
		for _, m := range r.Members {
			if m == a {
				shared = append(shared, r.ID)
				break
			}
		}
	}
	if len(shared) == 0 {
		return "", false
	}
	sort.Strings(shared)
	return shared[0], true
}

// AllowPrivateAcrossRooms reports whether private notes and whispers are
// unrestricted by room membership.
func (c *RoomsConfig) AllowPrivateAcrossRooms() bool { return c.PrivateAcrossRooms }

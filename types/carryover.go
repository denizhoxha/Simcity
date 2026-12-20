package types

import "time"

// CarryoverKind classifies a cross-session carryover entry (design v2
// M4).
type CarryoverKind string

const (
	CarryoverRelationship CarryoverKind = "relationship"
	CarryoverLedger       CarryoverKind = "ledger"
	CarryoverLesson       CarryoverKind = "lesson"
	CarryoverFact         CarryoverKind = "fact"
)

// KnownCarryoverKind reports whether k is one of the four defined kinds.
func KnownCarryoverKind(k CarryoverKind) bool {
	switch k {
	case CarryoverRelationship, CarryoverLedger, CarryoverLesson, CarryoverFact:
		return true
	}
	return false
}

// CarryoverEntry is one append-only cross-session memory record
// (design v2 M4): <data-dir>/memory/<agent>/carryover.jsonl, written by
// the session-end consolidation pass of an OPT-IN session. SessionID
// names the session the entry was distilled from; Provenance lists the
// raw event IDs (of that session) it was distilled from — never another
// memory. Origin is always "inferred": carryover is model-generated
// memory, quoted at most by its owning agent (R2.7).
type CarryoverEntry struct {
	MemoryID   string        `json:"memory_id"`
	SessionID  string        `json:"session_id"`
	Kind       CarryoverKind `json:"kind"`
	Origin     Origin        `json:"origin"`
	Summary    string        `json:"summary"`
	Provenance []string      `json:"provenance"`
	CreatedAt  time.Time     `json:"created_at"`
	Supersedes string        `json:"supersedes,omitempty"`
}

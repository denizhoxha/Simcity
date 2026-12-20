package types

import "time"

// MemoryEntry is one bounded-consolidation memory (R4.2):
// an append-only entry under <session>/memory/<agent>/index.jsonl. Every
// entry carries provenance linking it to the RAW source events (never to
// another memory), an origin label ("inferred": model-produced), and the
// consolidation metadata. Supersede-with-reference: a new entry may
// supersede an earlier one by memory_id; nothing is overwritten.
type MemoryEntry struct {
	MemoryID      string            `json:"memory_id"`
	Origin        Origin            `json:"origin"` // always "inferred" for consolidated notes
	Summary       string            `json:"summary"`
	Provenance    []string          `json:"provenance"`
	CreatedAt     time.Time         `json:"created_at"`
	Supersedes    string            `json:"supersedes,omitempty"`
	Consolidation ConsolidationMeta `json:"consolidation"`
}

// ConsolidationMeta records the model settings and prompt generation that
// produced an entry (R4.3, R5.3).
type ConsolidationMeta struct {
	Model         string  `json:"model"`
	Temperature   float64 `json:"temperature"`
	PromptVersion string  `json:"prompt_version"`
}

// NewMemoryID returns a fresh unique memory identifier.
func NewMemoryID() string { return "mem_" + NewUUIDv7() }

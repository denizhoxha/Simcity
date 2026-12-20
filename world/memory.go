package world

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"corridor/storage"
	"corridor/types"
)

// Bounded consolidation storage: the per-agent
// memory index <session>/memory/<agent>/index.jsonl is append-only. All
// access is centralized here: an agent's code path can only reach
// its OWN index through these methods.

// AppendMemoryEntry appends one memory entry to the agent's index. The
// world module is the single serialized writer.
func (h *Hub) AppendMemoryEntry(ctx context.Context, agentID string, entry types.MemoryEntry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.agentExists(agentID) {
		return fmt.Errorf("world: unknown agent %q", agentID)
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if err := h.records.AppendRecord(ctx, "memory", agentID, "index.jsonl", append(data, '\n')); err != nil {
		return err
	}
	h.metrics.recordMemoryEntry(entry.Supersedes != "")
	return nil
}

// ListMemories returns the agent's memory entries in append order. An
// agent may read only its OWN index; the observer may read any
// agent's index through Observer.Memories.
func (h *Hub) ListMemories(ctx context.Context, agentID string) ([]types.MemoryEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.agentExists(agentID) {
		return nil, fmt.Errorf("world: unknown agent %q", agentID)
	}
	return h.listMemoriesLocked(ctx, agentID)
}

func (h *Hub) listMemoriesLocked(ctx context.Context, agentID string) ([]types.MemoryEntry, error) {
	data, err := h.records.ReadRecord(ctx, "memory", agentID, "index.jsonl")
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var out []types.MemoryEntry
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var e types.MemoryEntry
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, fmt.Errorf("world: corrupt memory index entry for %q", agentID)
		}
		out = append(out, e)
	}
	return out, nil
}

// AdvanceMemoryCursors records the consolidation resume point per stream
// in the agent's checkpoint (memory references/version). Cursors
// only move forward; the update is idempotent.
func (h *Hub) AdvanceMemoryCursors(ctx context.Context, agentID string, cursors map[string]int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.agentExists(agentID) {
		return fmt.Errorf("world: unknown agent %q", agentID)
	}
	cp, err := h.loadCheckpoint(ctx, agentID)
	if err != nil {
		return err
	}
	if cp.MemoryCursors == nil {
		cp.MemoryCursors = map[string]int64{}
	}
	for stream, seq := range cursors {
		if cur, ok := cp.MemoryCursors[stream]; !ok || seq > cur {
			cp.MemoryCursors[stream] = seq
		}
	}
	cp.UpdatedAt = time.Now().UTC()
	return h.saveCheckpoint(ctx, cp)
}

// Memories returns the agent's memory entries (observer view).
func (o *Observer) Memories(ctx context.Context, agentID string) ([]types.MemoryEntry, error) {
	o.h.mu.Lock()
	defer o.h.mu.Unlock()
	return o.h.listMemoriesLocked(ctx, agentID)
}

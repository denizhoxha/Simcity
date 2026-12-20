package world

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"corridor/storage"
	"corridor/types"
)

// Cross-session carryover memory (design v2 M4, opt-in): the per-agent
// append-only file <data-dir>/memory/<agent>/carryover.jsonl lives OUTSIDE
// any one session and is written by the session-end consolidation pass.
// All access is centralized here (R2.7, R5.1): an agent's code path can
// only reach its OWN carryover through these methods, and anything
// exported and re-imported passes the same checks.

func asDataRecords(store storage.Store) storage.DataRecords {
	if dr, ok := store.(storage.DataRecords); ok {
		return dr
	}
	return nil
}

// lastCarryoverVersion returns the memory_id of the last entry in the
// agent's carryover file ("" when the file does not exist or is empty).
// It is recorded in session.json at session start so runs are
// independent and comparable (design v2 M4).
func lastCarryoverVersion(dr storage.DataRecords, agentID string) (string, error) {
	data, err := dr.ReadDataRecord("memory", agentID, "carryover.jsonl")
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	last := ""
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var e types.CarryoverEntry
		if err := json.Unmarshal(line, &e); err != nil {
			return "", fmt.Errorf("world: corrupt carryover file for %q", agentID)
		}
		if e.MemoryID != "" {
			last = e.MemoryID
		}
	}
	return last, nil
}

// AppendCarryover appends one carryover entry to the agent's
// cross-session file. The world module is the single serialized writer
// (R3.4, R6.3); the entry must be a valid carryover record.
func (h *Hub) AppendCarryover(ctx context.Context, agentID string, entry types.CarryoverEntry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.agentExists(agentID) {
		return fmt.Errorf("world: unknown agent %q", agentID)
	}
	if h.dataRec == nil {
		return errors.New("world: data-dir records unsupported")
	}
	if entry.MemoryID == "" || entry.Summary == "" || !types.KnownCarryoverKind(entry.Kind) {
		return errors.New("world: invalid carryover entry")
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if err := h.dataRec.AppendDataRecord("memory", agentID, "carryover.jsonl", append(data, '\n')); err != nil {
		return err
	}
	h.metrics.recordCarryoverAppended(1)
	return nil
}

// ListCarryover returns the agent's carryover entries in append order.
// An agent may read only its OWN carryover (R2.7); there is deliberately
// no observer view — the next session cannot read the old session's
// private streams, so a carryover reference without the owning agent is
// useless.
func (h *Hub) ListCarryover(ctx context.Context, agentID string) ([]types.CarryoverEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.agentExists(agentID) {
		return nil, fmt.Errorf("world: unknown agent %q", agentID)
	}
	if h.dataRec == nil {
		return nil, nil
	}
	data, err := h.dataRec.ReadDataRecord("memory", agentID, "carryover.jsonl")
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var out []types.CarryoverEntry
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var e types.CarryoverEntry
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, fmt.Errorf("world: corrupt carryover file for %q", agentID)
		}
		out = append(out, e)
	}
	return out, nil
}

// CarryoverEnabled reports whether the durable session config opted into
// cross-session memory (design v2 M4).
func (h *Hub) CarryoverEnabled() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg.Carryover
}

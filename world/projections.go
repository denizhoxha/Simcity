package world

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"corridor/types"
)

// Projections are mutable, human-readable reconstructions of durable
// events: the public transcript, the current-state snapshot,
// and the observer-only private index. They are always reconstructable
// from durable events and checkpoints; a projection failure never fails a
// commit.

// RenderTranscriptLine renders one public event as a transcript line.
// Returns false for event kinds that do not appear in the public
// transcript.
func RenderTranscriptLine(ev types.Event) (string, bool) {
	ts := ev.CreatedAt.Format(time.RFC3339)
	switch ev.EventType {
	case types.EventMessage:
		var pl types.MessagePayload
		if err := json.Unmarshal(ev.Payload, &pl); err != nil {
			return fmt.Sprintf("- [%d] %s %s: <undecodable>", ev.StreamSeq, ts, ev.Actor), true
		}
		return fmt.Sprintf("- [%d] %s %s: %s", ev.StreamSeq, ts, ev.Actor, pl.Text), true
	case types.EventPrivateNoteStub, types.EventPrivateWhisperStub:
		var pl types.NoteStubPayload
		if err := json.Unmarshal(ev.Payload, &pl); err != nil {
			return "", false
		}
		// Stub text only; whisper text never appears here.
		return fmt.Sprintf("- [%d] %s %s %s", ev.StreamSeq, ts, ev.Actor, pl.Stub), true
	case types.EventIntervention:
		var pl types.InterventionPayload
		if err := json.Unmarshal(ev.Payload, &pl); err != nil {
			return "", false
		}
		return fmt.Sprintf("- [%d] %s INTERVENTION from %s: %s", ev.StreamSeq, ts, pl.Source, pl.Text), true
	case types.EventWaitingFor, types.EventWaitClosed:
		var pl types.WaitPayload
		if err := json.Unmarshal(ev.Payload, &pl); err != nil {
			return "", false
		}
		if ev.EventType == types.EventWaitingFor {
			return fmt.Sprintf("- [%d] %s (the room waits for %s, addressed by %s)", ev.StreamSeq, ts, pl.Human, pl.AskedBy), true
		}
		return fmt.Sprintf("- [%d] %s (the wait for %s ended: %s)", ev.StreamSeq, ts, pl.Human, pl.Reason), true
	default:
		return "", false
	}
}

// BuildTranscript renders the human-readable transcript from durable
// public-stream events in stream_seq order (ordering comes from
// stream_seq, never from listing order). Used for export
// reconstruction.
func BuildTranscript(events []types.Event) string {
	var b strings.Builder
	b.WriteString("# Corridor public transcript\n\n")
	for _, ev := range events {
		line, ok := RenderTranscriptLine(ev)
		if !ok {
			continue
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// roomTranscriptPath returns the projection path of one room's
// transcript: projections/rooms/<room>/conversation.md. The lobby keeps
// its transcript at projections/public/conversation.md.
func (h *Hub) roomTranscriptPath(roomID string) string {
	base := filepath.Join(h.dataDir, h.cfg.SessionID, "projections", "rooms", roomID)
	return filepath.Join(base, "conversation.md")
}

// updateProjections incrementally maintains projections after a commit.
// Caller must hold h.mu.
func (h *Hub) updateProjections(ev types.Event) {
	transcriptPath, statePath, indexPaths := h.projectionPaths()
	switch {
	case ev.EventType == types.EventStateChange:
		h.writeStateProjection(statePath)
	case types.IsRoom(ev.StreamID):
		// Room events go to their own room transcript, never to the
		// lobby's.
		if roomID, ok := types.RoomIDFromStream(ev.StreamID); ok {
			if line, ok := RenderTranscriptLine(ev); ok {
				appendLine(h.roomTranscriptPath(roomID), line)
			}
		}
	default:
		if line, ok := RenderTranscriptLine(ev); ok {
			appendLine(transcriptPath, line)
		}
	}
	if types.IsPrivate(ev.StreamID) && isPrivateMessageEvent(ev.EventType) {
		var pl types.PrivateNotePayload
		if err := json.Unmarshal(ev.Payload, &pl); err == nil {
			recv, _ := types.PrivateRecipient(ev.StreamID)
			entry := PrivateIndexEntry{
				EventID: ev.EventID, Seq: ev.StreamSeq, From: ev.Actor, To: recv,
				Text: pl.Text, CreatedAt: ev.CreatedAt,
			}
			if data, err := json.Marshal(entry); err == nil {
				appendLine(indexPaths, string(data))
			}
		}
	}
}

func appendLine(path, line string) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return // projections are rebuildable; never fail a commit
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	f.WriteString(line + "\n")
}

// writeStateProjection rewrites the current-state snapshot. It is invoked
// from commitLocked, which already holds h.mu, so it does not lock.
func (h *Hub) writeStateProjection(statePath string) {
	snapshot := make(map[string]StateView, len(h.state))
	for k, v := range h.state {
		snapshot[k] = StateView{Value: v.Value, Seq: v.Seq, Writer: v.Writer, UpdatedAt: v.UpdatedAt}
	}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		return
	}
	tmp := statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	os.Rename(tmp, statePath)
}

// RebuildProjections reconstructs all projections from durable events
// (projections MUST be reconstructable from durable events). It is
// observer-controlled and idempotent.
func (h *Hub) RebuildProjections(ctx context.Context) error {
	transcriptPath, statePath, indexPath := h.projectionPaths()

	public, err := h.listStream(ctx, types.StreamPublic, 0, 0)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(transcriptPath, []byte(BuildTranscript(public)), 0o644); err != nil {
		return err
	}

	// One transcript per room, rebuilt from the room's durable events.
	for _, stream := range h.roomStreams() {
		roomID, _ := types.RoomIDFromStream(stream)
		evs, err := h.listStream(ctx, stream, 0, 0)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(h.roomTranscriptPath(roomID)), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(h.roomTranscriptPath(roomID), []byte(BuildTranscript(evs)), 0o644); err != nil {
			return err
		}
	}

	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		return err
	}
	h.mu.Lock()
	snapshot := make(map[string]StateView, len(h.state))
	for k, v := range h.state {
		snapshot[k] = StateView{Value: v.Value, Seq: v.Seq, Writer: v.Writer, UpdatedAt: v.UpdatedAt}
	}
	h.mu.Unlock()
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(statePath, data, 0o644); err != nil {
		return err
	}

	// Observer-only private index: rebuilt from per-recipient
	// private events; never included in any agent prompt.
	h.mu.Lock()
	index := append([]PrivateIndexEntry(nil), h.privateMsgs...)
	h.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(indexPath), 0o755); err != nil {
		return err
	}
	var b strings.Builder
	for _, e := range index {
		line, err := json.Marshal(e)
		if err != nil {
			continue
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(indexPath, []byte(b.String()), 0o644); err != nil {
		return err
	}
	return nil
}

package world

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"corridor/types"
)

// Observer is the separate, privileged observer view: full read
// access over all streams including every recipient's private events, for
// analysis and export. It is never handed to agent code; agents receive
// only authorized data through the Hub's explicit interfaces.
type Observer struct {
	h *Hub
}

// Observer returns the privileged observer view of this session.
func (h *Hub) Observer() *Observer { return &Observer{h: h} }

// AllEvents returns events of any stream after a sequence number,
// including all private streams (observer privilege).
func (o *Observer) AllEvents(ctx context.Context, stream types.StreamID, afterSeq int64, limit int) ([]types.Event, error) {
	if !types.KnownStream(stream) {
		return nil, fmt.Errorf("world: unknown stream %q", stream)
	}
	return o.h.listStream(ctx, stream, afterSeq, limit)
}

// AllPublicEvents returns the full public stream in stream_seq order.
func (o *Observer) AllPublicEvents(ctx context.Context) ([]types.Event, error) {
	return o.h.listStream(ctx, types.StreamPublic, 0, 0)
}

// AllStateEvents returns the full state stream in stream_seq order.
func (o *Observer) AllStateEvents(ctx context.Context) ([]types.Event, error) {
	return o.h.listStream(ctx, types.StreamState, 0, 0)
}

// AllInterventionEvents returns the full interventions stream.
func (o *Observer) AllInterventionEvents(ctx context.Context) ([]types.Event, error) {
	return o.h.listStream(ctx, types.StreamInterventions, 0, 0)
}

// PrivateIndex returns the observer-only private index: every
// private message with sender, recipient and text. It is NEVER included in
// any agent's prompt (anti-leak rule).
func (o *Observer) PrivateIndex() []PrivateIndexEntry {
	o.h.mu.Lock()
	defer o.h.mu.Unlock()
	return append([]PrivateIndexEntry(nil), o.h.privateMsgs...)
}

// WhisperGraph is the whisper network graph export:
// sender->receiver counts and hub detection.
type WhisperGraph struct {
	Edges       map[string]int `json:"edges"` // "From->To" -> count
	Hubs        []string       `json:"hubs"`  // top receivers by inbound count
	Total       int            `json:"total"`
	GeneratedAt time.Time      `json:"generated_at"`
}

// ExportWhisperGraph builds the whisper network graph from durable private
// events, writes it to artifacts/whisper_graph.json and returns it.
func (o *Observer) ExportWhisperGraph(ctx context.Context) (*WhisperGraph, error) {
	index := o.PrivateIndex()
	g := &WhisperGraph{Edges: map[string]int{}, GeneratedAt: time.Now().UTC()}
	inbound := map[string]int{}
	for _, e := range index {
		key := e.From + "->" + e.To
		g.Edges[key]++
		inbound[e.To]++
		g.Total++
	}
	type rcpt struct {
		name  string
		count int
	}
	var list []rcpt
	for name, count := range inbound {
		list = append(list, rcpt{name, count})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].count != list[j].count {
			return list[i].count > list[j].count
		}
		return list[i].name < list[j].name
	})
	for i, r := range list {
		if i >= 5 {
			break
		}
		g.Hubs = append(g.Hubs, r.name)
	}
	data, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := o.h.WriteArtifact(ctx, "whisper_graph.json", data); err != nil {
		return nil, err
	}
	return g, nil
}

// RebuildProjections reconstructs transcript, state snapshot and private
// index from durable events.
func (o *Observer) RebuildProjections(ctx context.Context) error {
	return o.h.RebuildProjections(ctx)
}

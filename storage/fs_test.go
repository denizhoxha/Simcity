package storage_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"corridor/storage"
	"corridor/types"
)

func newStore(t *testing.T) (*storage.FSStore, storage.StreamKey) {
	t.Helper()
	dir := t.TempDir()
	s, err := storage.NewFSStore(dir)
	if err != nil {
		t.Fatalf("NewFSStore: %v", err)
	}
	key := storage.StreamKey{Session: "sess-1", Stream: types.StreamPublic}
	return s, key
}

func TestPutGetListAfterCursor(t *testing.T) {
	ctx := context.Background()
	s, key := newStore(t)

	for seq := int64(1); seq <= 5; seq++ {
		ev := types.Event{EventID: "evt-" + string(rune('0'+seq)), StreamSeq: seq, Actor: "A"}
		if err := s.Put(ctx, key, seq, ev); err != nil {
			t.Fatalf("Put seq %d: %v", seq, err)
		}
	}

	// Get round-trip.
	data, err := s.Get(ctx, key, 3)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var ev types.Event
	jsonUnmarshal(t, data, &ev)
	if ev.EventID != "evt-3" {
		t.Fatalf("got event %q, want evt-3", ev.EventID)
	}

	// Get missing -> ErrNotFound.
	if _, err := s.Get(ctx, key, 99); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Get(99) err = %v, want ErrNotFound", err)
	}

	tests := []struct {
		name     string
		afterSeq int64
		limit    int
		wantSeqs []int64
	}{
		{"all", 0, 0, []int64{1, 2, 3, 4, 5}},
		{"after cursor 2", 2, 0, []int64{3, 4, 5}},
		{"limit 2", 0, 2, []int64{1, 2}},
		{"after last", 5, 0, nil},
		{"negative cursor", -1, 0, []int64{1, 2, 3, 4, 5}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs, err := s.ListAfter(ctx, key, tt.afterSeq, tt.limit)
			if err != nil {
				t.Fatalf("ListAfter: %v", err)
			}
			if len(objs) != len(tt.wantSeqs) {
				t.Fatalf("ListAfter(%d,%d) returned %d objects, want %d", tt.afterSeq, tt.limit, len(objs), len(tt.wantSeqs))
			}
			for i, o := range objs {
				if o.Seq != tt.wantSeqs[i] {
					t.Fatalf("object %d: seq %d, want %d", i, o.Seq, tt.wantSeqs[i])
				}
			}
		})
	}
}

func TestEventsAreImmutable(t *testing.T) {
	ctx := context.Background()
	s, key := newStore(t)
	ev := types.Event{EventID: "evt-1", StreamSeq: 1, Actor: "A"}
	if err := s.Put(ctx, key, 1, ev); err != nil {
		t.Fatalf("Put: %v", err)
	}
	err := s.Put(ctx, key, 1, types.Event{EventID: "evt-different", StreamSeq: 1, Actor: "B"})
	if !errors.Is(err, storage.ErrAlreadyExists) {
		t.Fatalf("re-Put err = %v, want ErrAlreadyExists", err)
	}
	// Original content unchanged.
	data, err := s.Get(ctx, key, 1)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var got types.Event
	jsonUnmarshal(t, data, &got)
	if got.EventID != "evt-1" {
		t.Fatalf("immutable violation: event changed to %q", got.EventID)
	}
}

func TestListAfterOrdersBySeqNotListingOrder(t *testing.T) {
	// R3.7: application ordering comes from stream_seq, never listing order.
	ctx := context.Background()
	s, key := newStore(t)
	// Commit out of order on disk (seqs 3, 1, 2).
	for _, seq := range []int64{3, 1, 2} {
		if err := s.Put(ctx, key, seq, types.Event{EventID: "evt", StreamSeq: seq}); err != nil {
			t.Fatalf("Put %d: %v", seq, err)
		}
	}
	objs, err := s.ListAfter(ctx, key, 0, 0)
	if err != nil {
		t.Fatalf("ListAfter: %v", err)
	}
	want := []int64{1, 2, 3}
	if len(objs) != len(want) {
		t.Fatalf("got %d objects, want %d", len(objs), len(want))
	}
	for i, o := range objs {
		if o.Seq != want[i] {
			t.Fatalf("position %d: seq %d, want %d (listing order leaked into results)", i, o.Seq, want[i])
		}
	}
}

func TestPrivateStreamLayout(t *testing.T) {
	ctx := context.Background()
	s, _ := newStore(t)
	key := storage.StreamKey{Session: "sess-1", Stream: types.PrivateStream("Bo")}
	if err := s.Put(ctx, key, 1, types.Event{EventID: "evt-p", StreamSeq: 1}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	// Layout: events/private/<recipient>/<seq>.json (R3.2).
	dir := s.Root() + "/sess-1/events/private/Bo"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "000000000001.json" {
		t.Fatalf("unexpected layout entries: %v", entries)
	}
}

func TestNoTempFilesLeftAfterPut(t *testing.T) {
	ctx := context.Background()
	s, key := newStore(t)
	if err := s.Put(ctx, key, 1, types.Event{EventID: "evt"}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	dir := filepath.Join(s.Root(), "sess-1", "events", "public")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if len(e.Name()) > 5 && e.Name()[len(e.Name())-5:] != ".json" {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestRecordsAndSessionConfig(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r, err := storage.NewFSRecords(dir, "sess-1")
	if err != nil {
		t.Fatalf("NewFSRecords: %v", err)
	}
	if r.Session() != "sess-1" {
		t.Fatalf("Session() = %q", r.Session())
	}
	if err := r.WriteRecord(ctx, "decisions", "Ada", "dec-1.json", []byte("one")); err != nil {
		t.Fatalf("WriteRecord: %v", err)
	}
	if err := r.WriteRecord(ctx, "decisions", "Ada", "dec-2.json", []byte("two")); err != nil {
		t.Fatalf("WriteRecord: %v", err)
	}
	got, err := r.ReadRecord(ctx, "decisions", "Ada", "dec-1.json")
	if err != nil || string(got) != "one" {
		t.Fatalf("ReadRecord = %q, %v", got, err)
	}
	entries, err := r.ListRecords(ctx, "decisions", "Ada")
	if err != nil {
		t.Fatalf("ListRecords: %v", err)
	}
	if len(entries) != 2 || entries[0].Name != "dec-1.json" || entries[1].Name != "dec-2.json" {
		t.Fatalf("ListRecords order wrong: %v", entries)
	}
	if _, err := r.ReadRecord(ctx, "decisions", "Ada", "missing.json"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing record err = %v, want ErrNotFound", err)
	}

	// Session config lives at <root>/<session>/session.json (R3.2).
	has, err := r.HasSessionConfig(ctx)
	if err != nil || has {
		t.Fatalf("HasSessionConfig = %v, %v", has, err)
	}
	if err := r.WriteSessionConfig(ctx, []byte(`{"session_id":"sess-1"}`)); err != nil {
		t.Fatalf("WriteSessionConfig: %v", err)
	}
	if _, err := os.Stat(dir + "/sess-1/session.json"); err != nil {
		t.Fatalf("session.json not at session root: %v", err)
	}
	has, err = r.HasSessionConfig(ctx)
	if err != nil || !has {
		t.Fatalf("HasSessionConfig = %v, %v", has, err)
	}
	cfg, err := r.ReadSessionConfig(ctx)
	if err != nil || string(cfg) != `{"session_id":"sess-1"}` {
		t.Fatalf("ReadSessionConfig = %q, %v", cfg, err)
	}
	// Records are session-scoped: <root>/<session>/<category>/<scope>/<name>.
	if _, err := os.Stat(dir + "/sess-1/decisions/Ada/dec-1.json"); err != nil {
		t.Fatalf("record not at session-scoped path: %v", err)
	}

	// Path traversal is rejected.
	if err := r.WriteRecord(ctx, "decisions", "../etc", "x.json", []byte("x")); err == nil {
		t.Fatal("WriteRecord accepted a traversal scope")
	}
}

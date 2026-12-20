// Package storage provides the durable event store (R3.1) and the session
// lifecycle records (R3.6). The event Store interface is deliberately
// minimal (Put/Get/List-after-cursor) so a future S3 adapter could be
// added; NONE ships in v1 (R3.1; N13/N17 deferred). Events are immutable
// once committed; commits are atomic (write-temp-then-rename).
package storage

import (
	"context"
	"errors"

	"corridor/types"
)

var (
	// ErrNotFound is returned by Get when no object is committed at the key.
	ErrNotFound = errors.New("storage: object not found")
	// ErrAlreadyExists is returned by Put when the target slot is occupied:
	// events are immutable (R3.2), so re-committing a seq is rejected.
	ErrAlreadyExists = errors.New("storage: object already exists (immutable)")
)

// StreamKey addresses an immutable event stream within a session.
type StreamKey struct {
	Session string
	Stream  types.StreamID
}

// StoredObject is one committed event object.
type StoredObject struct {
	Seq  int64
	Data []byte
}

// Store is the immutable event stream store (R3.1). The single serialized
// writer per stream is the world module (R3.4, R6.3, R3.11).
type Store interface {
	// Put writes obj at (key, seq) atomically (write-temp-then-rename).
	// It returns ErrAlreadyExists if the slot is occupied.
	Put(ctx context.Context, key StreamKey, seq int64, obj any) error

	// Get returns the committed object at (key, seq), or ErrNotFound.
	Get(ctx context.Context, key StreamKey, seq int64) ([]byte, error)

	// ListAfter returns objects with Seq > afterSeq in ASCENDING seq
	// order, capped at limit (<=0 means all). Application-level ordering
	// comes from stream_seq, never from listing order (R3.7).
	ListAfter(ctx context.Context, key StreamKey, afterSeq int64, limit int) ([]StoredObject, error)
}

// RecordEntry is one durable lifecycle record.
type RecordEntry struct {
	Scope string
	Name  string
	Data  []byte
}

// Records stores session lifecycle records under
// <session>/<category>/<scope>/<name> within the data directory: decision
// records, checkpoints and artifacts (R3.2, R3.6). Unlike events, these
// records are mutable lifecycle state (a decision record's stage is
// rewritten as it advances). A Records instance is scoped to one session.
type Records interface {
	// WriteRecord writes data atomically to <session>/<category>/<scope>/<name>.
	// scope may be "" (e.g. the artifacts category).
	WriteRecord(ctx context.Context, category, scope, name string, data []byte) error

	// AppendRecord appends data to <session>/<category>/<scope>/<name>,
	// creating it if needed. Used for append-only logs (the memory index,
	// R4.2); existing bytes are never rewritten.
	AppendRecord(ctx context.Context, category, scope, name string, data []byte) error

	// ReadRecord returns the record, or ErrNotFound.
	ReadRecord(ctx context.Context, category, scope, name string) ([]byte, error)

	// ListRecords returns all records of a category/scope, sorted by name.
	ListRecords(ctx context.Context, category, scope string) ([]RecordEntry, error)

	// WriteSessionConfig writes <session>/session.json atomically.
	WriteSessionConfig(ctx context.Context, data []byte) error

	// ReadSessionConfig returns the session config, or ErrNotFound.
	ReadSessionConfig(ctx context.Context) ([]byte, error)

	// HasSessionConfig reports whether the session config exists.
	HasSessionConfig(ctx context.Context) (bool, error)

	// Session returns the session this Records instance is scoped to.
	Session() string
}

// DataRecords stores DATA-DIR-scoped records under
// <data-dir>/<category>/<scope>/<name> — outside any one session. Used
// for cross-session agent memory (design v2 M4 carryover, R5.1).
type DataRecords interface {
	// AppendDataRecord appends data to <data-dir>/<category>/<scope>/<name>,
	// creating it if needed; existing bytes are never rewritten.
	AppendDataRecord(category, scope, name string, data []byte) error

	// ReadDataRecord returns the record, or ErrNotFound.
	ReadDataRecord(category, scope, name string) ([]byte, error)
}

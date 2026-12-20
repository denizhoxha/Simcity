package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// FSStore is the local filesystem Store implementation (R3.1, R3.2):
// immutable, sequenced event objects under a data directory. Commits are
// atomic via write-temp-then-rename. Consistency: the runner is the single
// serialized writer per stream (R3.4, R6.3).
type FSStore struct {
	root string
}

// NewFSStore creates the data directory tree if needed and returns a
// filesystem-backed Store rooted at root.
func NewFSStore(root string) (*FSStore, error) {
	if root == "" {
		return nil, errors.New("storage: empty root")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("storage: create data dir: %w", err)
	}
	// Startup diagnostic (R6.4): data directory must be writable.
	probe := filepath.Join(root, ".corridor-write-probe")
	if err := os.WriteFile(probe, []byte("ok"), 0o644); err != nil {
		return nil, fmt.Errorf("storage: data dir %s not writable: %w", root, err)
	}
	if err := os.Remove(probe); err != nil {
		return nil, fmt.Errorf("storage: data dir %s not writable: %w", root, err)
	}
	return &FSStore{root: root}, nil
}

// Root returns the data directory root.
func (s *FSStore) Root() string { return s.root }

func (s *FSStore) eventDir(key StreamKey) string {
	return filepath.Join(s.root, key.Session, "events", key.Stream.Slug())
}

func seqFileName(seq int64) string {
	return fmt.Sprintf("%012d.json", seq)
}

func parseSeqName(name string) (int64, bool) {
	if !strings.HasSuffix(name, ".json") {
		return 0, false
	}
	base := strings.TrimSuffix(name, ".json")
	seq, err := strconv.ParseInt(base, 10, 64)
	if err != nil || seq < 0 {
		return 0, false
	}
	return seq, true
}

// Put writes obj atomically. The object is marshaled to JSON. If the slot
// is occupied, ErrAlreadyExists is returned (events are immutable).
func (s *FSStore) Put(ctx context.Context, key StreamKey, seq int64, obj any) error {
	if seq <= 0 {
		return fmt.Errorf("storage: seq must be >= 1, got %d", seq)
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("storage: marshal: %w", err)
	}
	dir := s.eventDir(key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	target := filepath.Join(dir, seqFileName(seq))
	if _, err := os.Stat(target); err == nil {
		return ErrAlreadyExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Atomic commit: write-temp-then-rename (R3.1).
	tmp := target + fmt.Sprintf(".tmp-%d-%s", os.Getpid(), randSuffix())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Get returns the committed object data at (key, seq).
func (s *FSStore) Get(ctx context.Context, key StreamKey, seq int64) ([]byte, error) {
	data, err := os.ReadFile(filepath.Join(s.eventDir(key), seqFileName(seq)))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return data, nil
}

// ListAfter returns committed objects with Seq > afterSeq in ascending seq
// order (R3.7: ordering comes from seq, never from directory listing).
func (s *FSStore) ListAfter(ctx context.Context, key StreamKey, afterSeq int64, limit int) ([]StoredObject, error) {
	dir := s.eventDir(key)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	seqs := make([]int64, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		seq, ok := parseSeqName(e.Name())
		if !ok || seq <= afterSeq {
			continue
		}
		seqs = append(seqs, seq)
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	if limit > 0 && len(seqs) > limit {
		seqs = seqs[:limit]
	}
	out := make([]StoredObject, 0, len(seqs))
	for _, seq := range seqs {
		data, err := os.ReadFile(filepath.Join(dir, seqFileName(seq)))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // concurrent reader vs. cleanup; skip
			}
			return nil, err
		}
		out = append(out, StoredObject{Seq: seq, Data: data})
	}
	return out, nil
}

func randSuffix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "0000"
	}
	return hex.EncodeToString(b[:])
}

// FSRecords is the filesystem Records implementation: durable lifecycle
// records (decisions, checkpoints, artifacts) and the session config, all
// scoped to one session under <root>/<session>/ (R3.2 layout).
type FSRecords struct {
	root    string
	session string
}

// NewFSRecords returns a session-scoped Records implementation rooted at
// the same data directory as the event Store (R3.2 layout).
func NewFSRecords(root, session string) (*FSRecords, error) {
	if _, err := NewFSStore(root); err != nil {
		return nil, err
	}
	if err := validPathElem(session, false); err != nil {
		return nil, err
	}
	return &FSRecords{root: root, session: session}, nil
}

// Session returns the session this instance is scoped to.
func (r *FSRecords) Session() string { return r.session }

func validPathElem(s string, allowEmpty bool) error {
	if s == "" {
		if allowEmpty {
			return nil
		}
		return errors.New("storage: empty path element")
	}
	if s == "." || s == ".." || strings.ContainsAny(s, `/\`) {
		return fmt.Errorf("storage: invalid path element %q", s)
	}
	return nil
}

func (r *FSRecords) recordPath(category, scope, name string) (string, error) {
	dir, err := r.recordDir(category, scope)
	if err != nil {
		return "", err
	}
	if err := validPathElem(name, false); err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// recordDir returns the directory holding a category/scope's records.
func (r *FSRecords) recordDir(category, scope string) (string, error) {
	if err := validPathElem(category, false); err != nil {
		return "", err
	}
	if err := validPathElem(scope, true); err != nil {
		return "", err
	}
	parts := []string{r.root, r.session, category}
	if scope != "" {
		parts = append(parts, scope)
	}
	return filepath.Join(parts...), nil
}

// WriteRecord writes data atomically to <root>/<category>/<scope>/<name>.
func (r *FSRecords) WriteRecord(ctx context.Context, category, scope, name string, data []byte) error {
	p, err := r.recordPath(category, scope, name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + fmt.Sprintf(".tmp-%d-%s", os.Getpid(), randSuffix())
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// AppendRecord appends data atomically-enough for single-writer logs:
// one O_APPEND write after MkdirAll (the world module is the single
// serialized writer per stream, R3.4/R6.3). Existing bytes are never
// rewritten: the memory index is append-only (R4.2).
func (r *FSRecords) AppendRecord(ctx context.Context, category, scope, name string, data []byte) error {
	p, err := r.recordPath(category, scope, name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(data)
	return err
}

// dataPath resolves <root>/<category>/<scope>/<name> for data-dir-scoped
// records (design v2 M4 carryover).
func (s *FSStore) dataPath(category, scope, name string) (string, error) {
	if err := validPathElem(category, false); err != nil {
		return "", err
	}
	if err := validPathElem(scope, false); err != nil {
		return "", err
	}
	if err := validPathElem(name, false); err != nil {
		return "", err
	}
	return filepath.Join(s.root, category, scope, name), nil
}

// AppendDataRecord appends data to <root>/<category>/<scope>/<name>
// (data-dir scope, cross-session agent memory, R5.1).
func (s *FSStore) AppendDataRecord(category, scope, name string, data []byte) error {
	p, err := s.dataPath(category, scope, name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(data)
	return err
}

// ReadDataRecord returns the data-dir-scoped record, or ErrNotFound.
func (s *FSStore) ReadDataRecord(category, scope, name string) ([]byte, error) {
	p, err := s.dataPath(category, scope, name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return data, nil
}

// ReadRecord returns the record data, or ErrNotFound.
func (r *FSRecords) ReadRecord(ctx context.Context, category, scope, name string) ([]byte, error) {
	p, err := r.recordPath(category, scope, name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return data, nil
}

// ListRecords returns all records of a category/scope sorted by name.
func (r *FSRecords) ListRecords(ctx context.Context, category, scope string) ([]RecordEntry, error) {
	dir, err := r.recordDir(category, scope)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".tmp") || strings.Contains(e.Name(), ".tmp-") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	out := make([]RecordEntry, 0, len(names))
	for _, n := range names {
		data, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			return nil, err
		}
		out = append(out, RecordEntry{Scope: scope, Name: n, Data: data})
	}
	return out, nil
}

func (r *FSRecords) sessionConfigPath() (string, error) {
	if err := validPathElem(r.session, false); err != nil {
		return "", err
	}
	return filepath.Join(r.root, r.session, "session.json"), nil
}

// WriteSessionConfig writes <root>/<session>/session.json atomically.
func (r *FSRecords) WriteSessionConfig(ctx context.Context, data []byte) error {
	p, err := r.sessionConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + fmt.Sprintf(".tmp-%d-%s", os.Getpid(), randSuffix())
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// ReadSessionConfig returns the session config, or ErrNotFound.
func (r *FSRecords) ReadSessionConfig(ctx context.Context) ([]byte, error) {
	p, err := r.sessionConfigPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return data, nil
}

// HasSessionConfig reports whether the session config exists.
func (r *FSRecords) HasSessionConfig(ctx context.Context) (bool, error) {
	p, err := r.sessionConfigPath()
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(p); err == nil {
		return true, nil
	} else if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else {
		return false, err
	}
}

// Compile-time interface checks.
var (
	_ Store   = (*FSStore)(nil)
	_ Records = (*FSRecords)(nil)
)

package types

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"
)

// NewUUIDv7 returns a UUIDv7-style identifier (RFC 9562 layout): 48-bit
// unix-millisecond timestamp, version 7, random tail. Time-ordered and
// globally unique; used for event, decision and action IDs.
func NewUUIDv7() string {
	var b [16]byte
	ms := uint64(time.Now().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	if _, err := rand.Read(b[6:]); err != nil {
		panic("types: crypto/rand unavailable: " + err.Error())
	}
	b[6] = (b[6] & 0x0f) | 0x70 // version 7
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// NewEventID returns a fresh globally unique event ID.
func NewEventID() string { return "evt_" + NewUUIDv7() }

// NewDecisionID returns a fresh unique decision ID.
func NewDecisionID() string { return "dec_" + NewUUIDv7() }

// NewActionID returns a fresh unique, stable action ID. Action IDs are the
// idempotency keys for action application (R3.6).
func NewActionID() string { return "act_" + NewUUIDv7() }

// ActionEventID derives a deterministic, globally unique event ID from a
// stable action ID and a role suffix (R3.6 idempotency): re-applying an
// action reuses the same event IDs, and the store's immutability check
// makes a re-commit a no-op instead of a duplicate.
func ActionEventID(actionID, suffix string) string {
	s := strings.NewReplacer("/", "-", "\\", "-", ":", "-").Replace(suffix)
	return "evt_" + actionID + "__" + s
}

// NewSessionID returns a filesystem-safe, time-ordered session identifier.
func NewSessionID(topic string) string {
	slug := strings.ToLower(topic)
	var b strings.Builder
	lastDash := true
	for _, r := range slug {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case !lastDash:
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 40 {
			break
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "session"
	}
	return time.Now().UTC().Format("20060102-150405") + "_" + s
}

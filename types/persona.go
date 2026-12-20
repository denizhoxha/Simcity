package types

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Persona is a folder-based agent persona (R2.5): personas/<Name>/*.md.
// The folder name is the agent name. An optional decision-guidance.md
// (legacy name: DECISION.md) overrides the decision prompt for that
// persona.
const (
	// DecisionGuidanceFile is the persona decision-guidance file (R2.5).
	DecisionGuidanceFile = "decision-guidance.md"
	// LegacyDecisionFile is the pre-M5 name of the decision-guidance file;
	// it is still accepted so existing persona folders keep working.
	LegacyDecisionFile = "DECISION.md"
)

type Persona struct {
	Name    string            // folder name = agent name
	Files   map[string]string // base filename (e.g. "profile.md") -> content
	Version string            // sha256 over sorted contents (persona version, R4.3)
}

// LoadPersona reads a persona folder. Only top-level *.md files are read.
func LoadPersona(dir string) (*Persona, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(filepath.Clean(dir))
	if name == "." || name == string(filepath.Separator) {
		return nil, os.ErrInvalid
	}
	p := &Persona{Name: name, Files: map[string]string{}}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		p.Files[e.Name()] = string(data)
	}
	h := sha256.New()
	names := make([]string, 0, len(p.Files))
	for n := range p.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		h.Write([]byte(n))
		h.Write([]byte{0})
		h.Write([]byte(p.Files[n]))
	}
	p.Version = hex.EncodeToString(h.Sum(nil))[:16]
	return p, nil
}

// personaFileOrder is the dossier rendering order; other files follow
// alphabetically.
var personaFileOrder = []string{"profile.md", "interests.md", "views.md"}

// PromptBlock renders the persona dossier for prompt assembly (R2.6: an
// agent knows its own dossier; other agents' dossiers are not authorized).
func (p *Persona) PromptBlock() string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, n := range personaFileOrder {
		if c, ok := p.Files[n]; ok {
			b.WriteString("## " + strings.TrimSuffix(n, ".md") + "\n" + c + "\n\n")
			seen[n] = true
		}
	}
	rest := make([]string, 0, len(p.Files))
	for n := range p.Files {
		if !seen[n] && n != DecisionGuidanceFile && n != LegacyDecisionFile {
			rest = append(rest, n)
		}
	}
	sort.Strings(rest)
	for _, n := range rest {
		b.WriteString("## " + strings.TrimSuffix(n, ".md") + "\n" + p.Files[n] + "\n\n")
	}
	return strings.TrimSpace(b.String())
}

// DecisionGuidanceOverride returns the decision-guidance content if
// present (R2.5): decision-guidance.md (or the legacy DECISION.md)
// overrides the default decision prompt for this persona.
func (p *Persona) DecisionGuidanceOverride() (string, bool) {
	if c, ok := p.Files[DecisionGuidanceFile]; ok && strings.TrimSpace(c) != "" {
		return c, true
	}
	if c, ok := p.Files[LegacyDecisionFile]; ok && strings.TrimSpace(c) != "" {
		return c, true
	}
	return "", false
}

// Checkpoint is the per-agent recovery checkpoint (R4.3), persisted
// atomically under <session>/checkpoints/<agent>/checkpoint.json. It
// identifies lifecycle status, persona version, per-stream cursors,
// pending/in-progress decision IDs with lifecycle stage, memory refs
// (M4 hook), and model settings.
type Checkpoint struct {
	SessionID      string           `json:"session_id"`
	AgentID        string           `json:"agent_id"`
	SessionState   SessionState     `json:"session_state"`
	AgentState     AgentState       `json:"agent_state"`
	PersonaVersion string           `json:"persona_version"`
	Cursors        map[string]int64 `json:"cursors"` // stream string -> last processed seq (-1 = none)
	// MemoryCursors records, per stream, the last event seq included in a
	// consolidation pass (R4.3 "memory references/version"): the resume
	// point for bounded consolidation. Missing stream = nothing
	// consolidated (-1).
	MemoryCursors map[string]int64 `json:"memory_cursors,omitempty"`
	Pending       *PendingDecision `json:"pending,omitempty"`
	SleepUntil    *time.Time       `json:"sleep_until,omitempty"`
	MemoryRef     string           `json:"memory_ref,omitempty"` // M4 hook (R4.2), unused in v1
	ModelSettings ModelSettings    `json:"model_settings"`
	UpdatedAt     time.Time        `json:"updated_at"`
	SchemaVersion int              `json:"schema_version"`
}

// PendingDecision identifies in-progress work for crash recovery (R3.6,
// R4.3). Stage EVENTS_READ with no DecisionID means the cycle was
// interrupted before a decision existed; the interrupted LLM request may
// be repeated on recovery (R4.3).
type PendingDecision struct {
	DecisionID string          `json:"decision_id,omitempty"`
	ActionID   string          `json:"action_id,omitempty"`
	Stage      ProcessingStage `json:"stage"`
	ReadRanges []CursorRange   `json:"read_ranges,omitempty"`
}

// DefaultCheckpoint returns a checkpoint with all cursors at -1 (nothing
// processed) for the agent's subscribed streams.
func DefaultCheckpoint(sessionID, agentID string, streams []StreamID) *Checkpoint {
	cursors := make(map[string]int64, len(streams))
	for _, s := range streams {
		cursors[string(s)] = -1
	}
	return &Checkpoint{
		SessionID:     sessionID,
		AgentID:       agentID,
		SessionState:  SessionRunning,
		AgentState:    AgentActive,
		Cursors:       cursors,
		UpdatedAt:     time.Now().UTC(),
		SchemaVersion: SchemaVersion,
	}
}

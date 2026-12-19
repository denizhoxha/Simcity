package types

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// W-01 regression: the persona loader picks up the decision-guidance
// override (decision-guidance.md, R2.5) and still honors the legacy
// DECISION.md name.
func TestDecisionGuidanceOverrideLoad(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "profile.md"), []byte("# p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "decision-guidance.md"), []byte("# guidance\nwhisper often\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPersona(dir)
	if err != nil {
		t.Fatal(err)
	}
	g, ok := p.DecisionGuidanceOverride()
	if !ok || g != "# guidance\nwhisper often\n" {
		t.Fatalf("override = %q, ok = %v", g, ok)
	}
	// The guidance file must not duplicate into the dossier block.
	if contains(p.PromptBlock(), "guidance") {
		t.Fatal("decision guidance leaked into the dossier PromptBlock")
	}
}

func TestLegacyDecisionFileFallback(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "DECISION.md"), []byte("legacy guidance"), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPersona(dir)
	if err != nil {
		t.Fatal(err)
	}
	g, ok := p.DecisionGuidanceOverride()
	if !ok || g != "legacy guidance" {
		t.Fatalf("legacy override = %q, ok = %v", g, ok)
	}
}

func TestEmptyGuidanceIsNoOverride(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "decision-guidance.md"), []byte("   \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPersona(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.DecisionGuidanceOverride(); ok {
		t.Fatal("whitespace-only guidance reported as an override")
	}
}

// W-01 regression: all war-room personas in the repository load with a
// decision-guidance override, so the whisper invitation is durable and not
// prompt-luck.
func TestAllRepoPersonasLoadWithGuidance(t *testing.T) {
	entries, err := os.ReadDir("../personas-at-crisis")
	if err != nil {
		t.Fatalf("personas dir: %v", err)
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p, err := LoadPersona(filepath.Join("../personas-at-crisis", e.Name()))
		if err != nil {
			t.Fatalf("LoadPersona(%s): %v", e.Name(), err)
		}
		g, ok := p.DecisionGuidanceOverride()
		if !ok {
			t.Fatalf("persona %q loaded without a decision-guidance override", e.Name())
		}
		if !contains(g, "whisper") || !contains(g, "When to whisper") {
			t.Fatalf("persona %q guidance lacks a concrete whisper trigger", e.Name())
		}
		n++
	}
	if n < 7 {
		t.Fatalf("expected at least 7 personas, found %d", n)
	}
}

func contains(s, sub string) bool {
	return strings.Contains(s, sub)
}

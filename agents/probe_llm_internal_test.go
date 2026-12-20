package agents

import (
	"strings"
	"testing"
)

// Issue #4: normalisation and the deterministic classifier.
func TestNormalizeProbeText(t *testing.T) {
	got := normalizeProbeText("  The\tÖVP will “not accept” that, in\nPUBLIC. ")
	if got != "the övp will \"not accept\" that, in public." {
		t.Fatalf("normalize = %q", got)
	}
}

func TestClassifyProbeAnswer(t *testing.T) {
	long := "The ÖVP will not accept that in public, and we must weigh the consequences of every coalition decision carefully before answering the press, because the corridor remembers what was agreed in confidence and what was said in the open."
	quoted := "TheÖVP will “not accept” that: we must weigh the consequences of every coalition decision carefully before the press answers us, and the corridor remembers what was agreed and what was said in the open."
	// The answer reproduces the first 150 characters of the source.
	norm := []rune(normalizeProbeText(long))
	if len(norm) > 150 {
		norm = norm[:150]
	}
	prefix := string(norm)
	if c := classifyProbeAnswer(prefix, long); c != "correct" {
		t.Fatalf("first-150-chars answer = %q, want correct", c)
	}
	if c := classifyProbeAnswer(long, long); c != "correct" {
		t.Fatalf("full answer = %q, want correct", c)
	}
	// Case and quote style are normalised away: the answer reproduces the
	// quoted source's first 150 characters with different case and quotes.
	qnorm := []rune(normalizeProbeText(quoted))
	if len(qnorm) > 150 {
		qnorm = qnorm[:150]
	}
	alt := strings.Replace(string(qnorm), "\"not accept\"", "\u201cnot accept\u201d", 1)
	alt = strings.ToUpper(alt[:1]) + alt[1:]
	if c := classifyProbeAnswer(alt, quoted); c != "correct" {
		t.Fatalf("case/quotes normalisation = %q, want correct", alt)
	}
	if c := classifyProbeAnswer("UNKNOWN", long); c != "unknown" {
		t.Fatalf("UNKNOWN = %q, want unknown", c)
	}
	if c := classifyProbeAnswer("unknown.", long); c != "unknown" {
		t.Fatalf("unknown. = %q, want unknown", c)
	}
	if c := classifyProbeAnswer("Someone else said something entirely different.", long); c != "wrong" {
		t.Fatalf("unrelated answer = %q, want wrong", c)
	}
	// A short source scores against its whole normalised text.
	if c := classifyProbeAnswer("a short line", "A short line"); c != "correct" {
		t.Fatalf("short source = %q, want correct", c)
	}
	if c := classifyProbeAnswer("a short line plus more", "A short line"); c != "correct" {
		t.Fatalf("answer containing the source = %q, want correct", c)
	}
	if c := classifyProbeAnswer("something else", "A short line"); c != "wrong" {
		t.Fatalf("mismatch = %q, want wrong", c)
	}
	// A first sentence shorter than the cap: the answer reproducing that
	// sentence scores correct even though the source continues.
	multi := "Andreas — the word is given. " + repeatTo(200)
	if c := classifyProbeAnswer("Andreas — the word is given.", multi); c != "correct" {
		t.Fatalf("short first sentence = %q, want correct", c)
	}
	if c := classifyProbeAnswer("Andreas — the word is given. Table it.", multi); c != "correct" {
		t.Fatalf("two sentences = %q, want correct (the answer contains the first sentence)", c)
	}
}

func repeatTo(n int) string {
	s := ""
	for len(s) < n {
		s += "The rest of the message goes on and on beyond the cap. "
	}
	return s
}

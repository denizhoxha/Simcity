package types

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Name matching shared by the recall probe, retrieval salience and the
// world's address detection for human participants: all of them must
// answer "does this text mention this participant by name?" the same way.

// NamesParticipant reports whether text mentions the agent by name: either the
// full persona name, or any whitespace-separated token of it (a first or
// last name) standing as a word. Corridor dialogue typically addresses
// agents by a single name ("Andreas —"), so matching only the full name
// would score a realistic session 0/0 on the addressed classes.
//
// The boundary rule is rune-aware: a boundary is the start/end of the text
// or any rune that is not a letter, digit or hyphen. The apostrophe —
// ASCII ' and typographic ’ — is therefore a boundary, so the possessive
// "Babler's" / "Andreas’s" matches "Babler", while a name embedded inside
// a longer word ("Bablerism", and the non-ASCII "Bablerö") does not. A
// hyphen stays a name byte, so "Meinl-Reisinger" matches as one token.
func NamesParticipant(text, agentName string) bool {
	if agentName == "" || text == "" {
		return false
	}
	if wordContains(text, agentName) {
		return true
	}
	for _, tok := range strings.Fields(agentName) {
		if wordContains(text, tok) {
			return true
		}
	}
	return false
}

// wordContains reports whether text contains tok as a standalone word:
// every occurrence must be bounded on both sides by a name boundary, so a
// name embedded inside a longer word does not match.
func wordContains(text, tok string) bool {
	if tok == "" {
		return false
	}
	for offset := 0; ; {
		rel := strings.Index(text[offset:], tok)
		if rel < 0 {
			return false
		}
		i := offset + rel
		j := i + len(tok)
		if nameBoundaryBefore(text, i) && nameBoundaryAfter(text, j) {
			return true
		}
		offset = i + 1
	}
}

// nameBoundaryBefore reports whether the rune immediately before index i
// (exclusive) is a name boundary. i < 0 means start of text: a boundary.
func nameBoundaryBefore(text string, i int) bool {
	if i <= 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(text[:i])
	return !isNameRune(r)
}

// nameBoundaryAfter reports whether the rune at index j is a name
// boundary. j >= len(text) means end of text: a boundary.
func nameBoundaryAfter(text string, j int) bool {
	if j >= len(text) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(text[j:])
	return !isNameRune(r)
}

// isNameRune reports whether r can be part of a name word (any Unicode
// letter, digit or hyphen); everything else — whitespace, punctuation
// including the ASCII and typographic apostrophes — is a word boundary.
func isNameRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-'
}

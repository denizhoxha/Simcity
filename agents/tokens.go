package agents

import "unicode/utf8"

// EstimateTokens is THE token estimator of the codebase (design v2 M1):
// a simple stdlib rule, documented here and used everywhere — prompt
// budgets, section shares, retrieval scoring and consolidation triggers
// all call this one function. Rule: one token per 4 bytes of UTF-8 text
// (the classic chars/4 approximation), rounded up, minimum 0. It is a
// deliberate underestimate for CJK text and an overestimate for symbol-
// dense JSON; both are acceptable for budget shares that are themselves
// estimates.
func EstimateTokens(s string) int {
	n := utf8.RuneCountInString(s) / 4
	if utf8.RuneCountInString(s)%4 != 0 && utf8.RuneCountInString(s) > 0 {
		n++
	}
	return n
}

package types

// PromptBudgetConfig is the prompt budget and retrieval-scoring
// configuration (design v2 sections 3/5, owner decision 7): a total
// prompt token budget with fixed per-section shares of the remainder,
// plus the retrieval scoring weights. Defaults live in agents
// (DefaultPromptBudget) and are recorded in the session config at
// session creation. Shares are fractions of the tokens left after the
// never-truncated sections (persona, rules, world state, new events).
type PromptBudgetConfig struct {
	TotalTokens      int     `json:"total_tokens"`
	PrivateShare     float64 `json:"private_share"`     // share of the remainder for private exchanges
	PublicShare      float64 `json:"public_share"`      // share of the remainder for the public conversation
	NotesShare       float64 `json:"notes_share"`       // share of the remainder for consolidated notes (M2)
	CarryoverShare   float64 `json:"carryover_share"`   // share of the remainder for carryover (M4)
	CarryoverCap     int     `json:"carryover_cap"`     // hard cap (tokens) for the carryover digest
	WRecency         float64 `json:"w_recency"`         // retrieval weight: sequence-distance recency
	WRelevance       float64 `json:"w_relevance"`       // retrieval weight: keyword relevance
	WSalience        float64 `json:"w_salience"`        // retrieval weight: rule-based salience
	RecencyTau       int     `json:"recency_tau"`       // recency decay horizon in sequence steps
	ConsolidateAbove int     `json:"consolidate_above"` // M2: unconsolidated overflow tokens that trigger consolidation
	// ConsolidateMaxInput caps one consolidation call's raw-event input
	// (tokens); the backlog is chewed oldest-first across passes.
	ConsolidateMaxInput int `json:"consolidate_max_input"`
}

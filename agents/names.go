package agents

import "corridor/types"

// namesAgent reports whether text mentions the agent by name; see
// types.NamesParticipant for the matching rule.
func namesAgent(text, agentName string) bool { return types.NamesParticipant(text, agentName) }
